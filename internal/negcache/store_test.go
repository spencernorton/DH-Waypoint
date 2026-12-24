package negcache

import (
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/stretchr/testify/require"
)

func synthHash(i uint64) protocol.InfoHash {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], i)
	sum := sha1.Sum(buf[:])
	return protocol.InfoHashV1(protocol.ID(sum))
}

func TestStorePutContainsFilterExpiryAndPersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "negcache.bin")
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	cfg := Config{
		Enabled:     true,
		Path:        path,
		MaxEntries:  16_384,
		RejectTTL:   90 * 24 * time.Hour,
		UnmappedTTL: 14 * 24 * time.Hour,
	}
	s, err := Open(cfg, NewMetrics())
	require.NoError(t, err)

	hRej := synthHash(1)
	hUnm := synthHash(2)
	hMiss := synthHash(3)

	s.Put(hRej, ReasonAdult, 0, now)
	s.Put(hUnm, ReasonUnmapped, 0, now)
	require.NoError(t, s.Sync())

	reason, hit := s.Contains(hRej, now.Add(time.Hour))
	require.True(t, hit)
	require.Equal(t, ReasonAdult, reason)

	reason, hit = s.Contains(hUnm, now.Add(13*24*time.Hour))
	require.True(t, hit)
	require.Equal(t, ReasonUnmapped, reason)

	// Unmapped expires at 14d while hard reject remains valid at 30d.
	_, hit = s.Contains(hUnm, now.Add(15*24*time.Hour))
	require.False(t, hit)
	reason, hit = s.Contains(hRej, now.Add(30*24*time.Hour))
	require.True(t, hit)
	require.Equal(t, ReasonAdult, reason)

	// Filter drops active hits and keeps misses/expired.
	kept, skipped := s.Filter([]protocol.InfoHash{hRej, hUnm, hMiss}, now.Add(15*24*time.Hour))
	require.Equal(t, 1, skipped)
	require.Equal(t, []protocol.InfoHash{hUnm, hMiss}, kept)

	// Delete clears an entry immediately.
	require.True(t, s.Delete(hRej))
	_, hit = s.Contains(hRej, now.Add(time.Hour))
	require.False(t, hit)

	// Re-insert and verify persistence across close + reopen.
	s.Put(hRej, ReasonJunkMalware, 0, now)
	require.NoError(t, s.Close())

	s2, err := Open(cfg, NewMetrics())
	require.NoError(t, err)
	defer func() { require.NoError(t, s2.Close()) }()

	reason, hit = s2.Contains(hRej, now.Add(time.Hour))
	require.True(t, hit)
	require.Equal(t, ReasonJunkMalware, reason)
}

func TestStoreBucketEvictsEarliestExpiry(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	s, err := Open(Config{
		Enabled:    true,
		MaxEntries: minBuckets * slotsPerBucket,
	}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	// Find 9 distinct hashes that map to bucket 0 under this store's random salt.
	bucketZero := make([]protocol.InfoHash, 0, 9)
	for i := uint64(1); len(bucketZero) < 9; i++ {
		var id protocol.ID
		binary.LittleEndian.PutUint64(id[0:8], i)
		binary.LittleEndian.PutUint64(id[8:16], i*0x9e3779b97f4a7c15)
		h := protocol.InfoHashV1(id)
		if _, b := s.keyAndBucket(h); b == 0 {
			bucketZero = append(bucketZero, h)
		}
	}

	// Slot 0 gets the shortest TTL (1h); slots 1..7 get 24h..168h.
	for i := 0; i < 8; i++ {
		s.Put(bucketZero[i], ReasonUnmapped, time.Duration(i+1)*time.Hour, now)
	}
	// 9th entry in same bucket must evict slot 0 (shortest TTL).
	s.Put(bucketZero[8], ReasonAdult, 90*24*time.Hour, now)

	_, hit0 := s.Contains(bucketZero[0], now.Add(time.Minute))
	require.False(t, hit0, "earliest-expiry entry should have been evicted")
	for i := 1; i < 9; i++ {
		_, hit := s.Contains(bucketZero[i], now.Add(time.Minute))
		require.True(t, hit, "entry %d should remain cached", i)
	}
	require.Equal(t, uint64(1), s.Stats().Evictions)
}

func TestStoreV2KeyedSaltHidesRawPrefixAndRejectsCSAMAndProtectsSafetyOnEviction(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "negcache.bin")
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	// Seed a legacy v1 file on disk; Open must reinitialize to v2 with a non-zero salt.
	legacySize := int64(headerSize) + int64(minBuckets)*int64(bucketSize)
	legacy := make([]byte, legacySize)
	copy(legacy[0:8], fileMagic)
	binary.LittleEndian.PutUint32(legacy[8:12], 1) // legacy v1
	binary.LittleEndian.PutUint32(legacy[12:16], slotSize)
	binary.LittleEndian.PutUint32(legacy[16:20], slotsPerBucket)
	binary.LittleEndian.PutUint64(legacy[24:32], minBuckets)
	require.NoError(t, os.WriteFile(path, legacy, 0o600))

	s, err := Open(Config{Enabled: true, Path: path, MaxEntries: minBuckets * slotsPerBucket}, nil)
	require.NoError(t, err)

	// 1. ReasonCSAM must NEVER be persisted in negcache.
	csamID := protocol.ID{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x11, 0x22, 0x33, 0x44}
	s.Put(protocol.InfoHashV1(csamID), ReasonCSAM, 90*24*time.Hour, now)
	_, csamHit := s.Contains(protocol.InfoHashV1(csamID), now.Add(time.Minute))
	require.False(t, csamHit)

	// 2. Non-CSAM entry must be stored keyed — raw 16-byte prefix must NOT appear on disk.
	rawID := protocol.ID{0xaa, 0xbb, 0xcc, 0xdd, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xfe, 0xed, 0xfa, 0x01, 0x02, 0x03, 0x04}
	s.Put(protocol.InfoHashV1(rawID), ReasonAdult, 90*24*time.Hour, now)
	require.NoError(t, s.Sync())
	require.NoError(t, s.Close())

	onDisk, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, fileVersion, binary.LittleEndian.Uint32(onDisk[8:12]))
	require.False(t, isAllZeroBytes(onDisk[saltOffset:saltOffset+saltSize]))
	require.NotContains(t, string(onDisk), string(rawID[0:16]), "raw 128-bit infohash prefix must never appear in v2 negcache.bin")
	require.NotContains(t, string(onDisk), string(csamID[0:16]))

	// 3. Reopen preserves salt and lookup hit, and eviction prefers non-protected over protected reasons.
	s2, err := Open(Config{Enabled: true, Path: path, MaxEntries: minBuckets * slotsPerBucket}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, s2.Close()) }()
	r, hit := s2.Contains(protocol.InfoHashV1(rawID), now.Add(time.Minute))
	require.True(t, hit)
	require.Equal(t, ReasonAdult, r)

	bucketOne := make([]protocol.InfoHash, 0, 9)
	for i := uint64(1); len(bucketOne) < 9; i++ {
		var id protocol.ID
		binary.LittleEndian.PutUint64(id[0:8], i+100_000)
		binary.LittleEndian.PutUint64(id[8:16], i*0x517cc1b727220a95)
		h := protocol.InfoHashV1(id)
		if _, b := s2.keyAndBucket(h); b == 1 {
			bucketOne = append(bucketOne, h)
		}
	}
	// Slot 0 is protected (ReasonPrivate) with shortest TTL (1h); slots 1..7 are ReasonUnmapped with longer TTLs (2h..8h).
	s2.Put(bucketOne[0], ReasonPrivate, 1*time.Hour, now)
	for i := 1; i < 8; i++ {
		s2.Put(bucketOne[i], ReasonUnmapped, time.Duration(i+1)*time.Hour, now)
	}
	s2.Put(bucketOne[8], ReasonNamePolicy, 90*24*time.Hour, now)
	_, privHit := s2.Contains(bucketOne[0], now.Add(time.Minute))
	require.True(t, privHit, "protected ReasonPrivate slot must not be evicted while non-protected slots exist")
	_, unmapped1Hit := s2.Contains(bucketOne[1], now.Add(time.Minute))
	require.False(t, unmapped1Hit, "earliest non-protected ReasonUnmapped slot must be evicted first")
}

func TestStoreSeedFromReaderAndConcurrentAccess(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	s, err := Open(Config{Enabled: true, MaxEntries: 32_768}, NewMetrics())
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()

	var sb strings.Builder
	sb.WriteString("# comment line\n\n")
	for i := uint64(1); i <= 200; i++ {
		sb.WriteString(fmt.Sprintf("\\x%s\textra_col\n", synthHash(i).String()))
	}
	n, err := s.SeedFromReader(strings.NewReader(sb.String()), ReasonLegacyPruned, 90*24*time.Hour, now)
	require.NoError(t, err)
	require.Equal(t, int64(200), n)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := uint64(1); i <= 200; i++ {
				h := synthHash(i)
				_, _ = s.Contains(h, now.Add(time.Minute))
				if i%10 == uint64(id) {
					s.Put(synthHash(1000+uint64(id)*1000+i), ReasonNamePolicy, 24*time.Hour, now)
				}
			}
		}(g)
	}
	wg.Wait()
	require.GreaterOrEqual(t, s.Stats().Hits, uint64(1600))
}

func TestStorePurgeReasonAndReasonCounts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "negcache.bin")
	tOld := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	cfg := Config{
		Enabled:     true,
		Path:        path,
		MaxEntries:  16_384,
		RejectTTL:   90 * 24 * time.Hour,
		UnmappedTTL: 14 * 24 * time.Hour,
	}
	s, err := Open(cfg, NewMetrics())
	require.NoError(t, err)

	oldUnsafe := synthHash(10)
	newUnsafe := synthHash(11)
	adult := synthHash(12)
	legacy := synthHash(13)
	expiredHash := synthHash(14)

	s.Put(oldUnsafe, ReasonUnsafePayload, 90*24*time.Hour, tOld)
	s.Put(newUnsafe, ReasonUnsafePayload, 90*24*time.Hour, tNew)
	s.Put(adult, ReasonAdult, 90*24*time.Hour, tNew)
	s.Put(legacy, ReasonLegacyPruned, 90*24*time.Hour, tOld)
	s.Put(expiredHash, ReasonUnmapped, time.Hour, tOld)

	counts, expired := s.ReasonCounts(now)
	require.Equal(t, int64(2), counts[ReasonUnsafePayload])
	require.Equal(t, int64(1), counts[ReasonAdult])
	require.Equal(t, int64(1), counts[ReasonLegacyPruned])
	require.Equal(t, int64(1), expired)

	// Targeted purge: only unsafe_payload written on/after Dec 9 (expiry >= Dec 9 + 90d).
	cutoffExp := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC).Add(90 * 24 * time.Hour)
	purged, err := s.PurgeReason(ReasonUnsafePayload, cutoffExp)
	require.NoError(t, err)
	require.Equal(t, int64(1), purged)

	_, hit := s.Contains(newUnsafe, now)
	require.False(t, hit, "new unsafe_payload entry should be purged")
	_, hit = s.Contains(oldUnsafe, now)
	require.True(t, hit, "older unsafe_payload entry should remain")
	_, hit = s.Contains(adult, now)
	require.True(t, hit, "unrelated reason must remain")
	_, hit = s.Contains(legacy, now)
	require.True(t, hit, "legacy_pruned entry must remain")

	// Purge remaining unsafe_payload entries regardless of expiry and verify across reopen.
	purged, err = s.PurgeReason(ReasonUnsafePayload, time.Time{})
	require.NoError(t, err)
	require.Equal(t, int64(1), purged)
	require.NoError(t, s.Close())

	s2, err := Open(cfg, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, s2.Close()) }()
	_, hit = s2.Contains(oldUnsafe, now)
	require.False(t, hit)
	_, hit = s2.Contains(adult, now)
	require.True(t, hit)
	_, hit = s2.Contains(legacy, now)
	require.True(t, hit)
}
