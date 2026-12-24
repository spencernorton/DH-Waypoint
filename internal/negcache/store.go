package negcache

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"golang.org/x/sys/unix"
)

// Reason classifies why an infohash was negatively cached.
// Transient processor or network errors must never be cached.
type Reason uint8

const (
	ReasonNone           Reason = 0
	ReasonPrivate        Reason = 1
	ReasonCSAM           Reason = 2
	ReasonNamePolicy     Reason = 3
	ReasonNoAllowedMedia Reason = 4
	ReasonUnsafePayload  Reason = 5
	ReasonAdult          Reason = 6
	ReasonJunkMalware    Reason = 7
	ReasonNonEnglish     Reason = 8
	ReasonScopeExcluded  Reason = 9
	ReasonUnmapped       Reason = 10
	ReasonLegacyPruned   Reason = 11
)

func (r Reason) String() string {
	switch r {
	case ReasonPrivate:
		return "private"
	case ReasonCSAM:
		return "csam"
	case ReasonNamePolicy:
		return "name_policy"
	case ReasonNoAllowedMedia:
		return "no_allowed_media"
	case ReasonUnsafePayload:
		return "unsafe_payload"
	case ReasonAdult:
		return "adult"
	case ReasonJunkMalware:
		return "junk_malware"
	case ReasonNonEnglish:
		return "non_english"
	case ReasonScopeExcluded:
		return "scope_excluded"
	case ReasonUnmapped:
		return "unmapped"
	case ReasonLegacyPruned:
		return "legacy_pruned"
	default:
		return "unknown"
	}
}

// ParseReason converts a CLI/config string into a Reason enum.
func ParseReason(s string) (Reason, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "private":
		return ReasonPrivate, nil
	case "csam":
		return ReasonCSAM, nil
	case "name_policy":
		return ReasonNamePolicy, nil
	case "no_allowed_media":
		return ReasonNoAllowedMedia, nil
	case "unsafe_payload":
		return ReasonUnsafePayload, nil
	case "adult":
		return ReasonAdult, nil
	case "junk_malware":
		return ReasonJunkMalware, nil
	case "non_english":
		return ReasonNonEnglish, nil
	case "scope_excluded":
		return ReasonScopeExcluded, nil
	case "unmapped":
		return ReasonUnmapped, nil
	case "legacy_pruned", "rejected":
		return ReasonLegacyPruned, nil
	default:
		return ReasonNone, fmt.Errorf("negcache: unknown reason %q", s)
	}
}

const (
	fileMagic       = "DHWNEG01"
	fileVersion     = uint32(2)
	headerSize      = 64
	saltOffset      = 32
	saltSize        = 32
	slotSize        = 24
	slotsPerBucket  = 8
	bucketSize      = slotSize * slotsPerBucket // 192 bytes
	lockStripes     = 256
	minBuckets      = 1024
	maxBucketsLimit = 16_777_216 // 134M slots max (~3.2 GiB)
)

// Entry represents a single negative cache record for batch inserts.
type Entry struct {
	Hash   protocol.InfoHash
	Reason Reason
	TTL    time.Duration
}

// Stats summarizes negative cache geometry and lifetime counters.
type Stats struct {
	Enabled   bool
	Path      string
	Buckets   uint64
	Slots     uint64
	SizeBytes int64
	Hits      uint64
	Misses    uint64
	Expired   uint64
	Writes    uint64
	Evictions uint64
}

// Store is a fixed-capacity, 8-way set-associative, sharded-lock negative
// infohash table backed by mmap (or an in-memory slice when Path is empty).
//
// Each 24-byte slot holds:
//   - bytes [0:16]:  128-bit keyed digest of the infohash (SHA-256(salt || len || raw)[:16])
//   - bytes [16:20]: little-endian uint32 Unix expiry timestamp (0 = empty)
//   - byte  [20]:    Reason enum (ReasonCSAM is never stored in negcache; CSAM
//                    blocks live exclusively in csamblocklist double-hash storage)
//   - byte  [21]:    flags (reserved)
//   - bytes [22:24]: reserved (zero)
type Store struct {
	cfg        Config
	metrics    *Metrics
	file       *os.File
	data       []byte
	mmapped    bool
	numBuckets uint64
	salt       [saltSize]byte
	stripes    [lockStripes]sync.RWMutex
	mmapMu     sync.RWMutex
	closed     atomic.Bool

	hits      atomic.Uint64
	misses    atomic.Uint64
	expired   atomic.Uint64
	writes    atomic.Uint64
	evictions atomic.Uint64
}

// Open initializes or opens a negative hash cache according to cfg.
// When cfg.Enabled is false, returns (nil, nil).
func Open(cfg Config, metrics *Metrics) (*Store, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if cfg.MaxEntries == 0 {
		cfg.MaxEntries = NewDefaultConfig().MaxEntries
	}
	if cfg.RejectTTL <= 0 {
		cfg.RejectTTL = NewDefaultConfig().RejectTTL
	}
	if cfg.UnmappedTTL <= 0 {
		cfg.UnmappedTTL = NewDefaultConfig().UnmappedTTL
	}

	buckets := (cfg.MaxEntries + slotsPerBucket - 1) / slotsPerBucket
	if buckets < minBuckets {
		buckets = minBuckets
	}
	if buckets > maxBucketsLimit {
		return nil, fmt.Errorf("negcache: requested buckets %d exceeds limit %d", buckets, maxBucketsLimit)
	}
	totalBytes := int64(headerSize) + int64(buckets)*int64(bucketSize)

	s := &Store{
		cfg:        cfg,
		metrics:    metrics,
		numBuckets: buckets,
	}

	if cfg.Path == "" {
		if _, err := rand.Read(s.salt[:]); err != nil {
			return nil, fmt.Errorf("negcache: generate salt: %w", err)
		}
		s.data = make([]byte, totalBytes)
		s.writeHeader()
		if metrics != nil {
			metrics.SetCapacity(buckets * slotsPerBucket)
		}
		return s, nil
	}

	if err := os.MkdirAll(filepath.Dir(cfg.Path), 0o750); err != nil {
		return nil, fmt.Errorf("negcache: mkdir: %w", err)
	}
	f, err := os.OpenFile(cfg.Path, os.O_RDWR|os.O_CREATE, 0o640)
	if err != nil {
		return nil, fmt.Errorf("negcache: open %s: %w", cfg.Path, err)
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("negcache: stat: %w", err)
	}

	reinit := info.Size() == 0
	if !reinit {
		var hdr [headerSize]byte
		if info.Size() < headerSize {
			reinit = true
		} else if _, err := f.ReadAt(hdr[:], 0); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("negcache: read header: %w", err)
		} else if string(hdr[0:8]) != fileMagic ||
			binary.LittleEndian.Uint32(hdr[8:12]) != fileVersion ||
			binary.LittleEndian.Uint32(hdr[12:16]) != slotSize ||
			binary.LittleEndian.Uint32(hdr[16:20]) != slotsPerBucket ||
			isAllZeroBytes(hdr[saltOffset:saltOffset+saltSize]) {
			reinit = true
		} else {
			existingBuckets := binary.LittleEndian.Uint64(hdr[24:32])
			expectedSize := int64(headerSize) + int64(existingBuckets)*int64(bucketSize)
			if existingBuckets < minBuckets || existingBuckets > maxBucketsLimit || info.Size() != expectedSize {
				reinit = true
			} else {
				// Preserve existing valid v2 file geometry and secret salt on reopen.
				s.numBuckets = existingBuckets
				totalBytes = expectedSize
				copy(s.salt[:], hdr[saltOffset:saltOffset+saltSize])
			}
		}
	}

	if reinit {
		if _, err := rand.Read(s.salt[:]); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("negcache: generate salt: %w", err)
		}
		if err := f.Truncate(0); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("negcache: truncate reset: %w", err)
		}
		if err := f.Truncate(totalBytes); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("negcache: truncate size: %w", err)
		}
	}

	mapped, err := unix.Mmap(int(f.Fd()), 0, int(totalBytes), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("negcache: mmap: %w", err)
	}

	s.file = f
	s.data = mapped
	s.mmapped = true
	if reinit {
		s.writeHeader()
		_ = unix.Msync(s.data[:headerSize], unix.MS_SYNC)
	}
	if metrics != nil {
		metrics.SetCapacity(s.numBuckets * slotsPerBucket)
	}
	return s, nil
}

func (s *Store) writeHeader() {
	copy(s.data[0:8], fileMagic)
	binary.LittleEndian.PutUint32(s.data[8:12], fileVersion)
	binary.LittleEndian.PutUint32(s.data[12:16], slotSize)
	binary.LittleEndian.PutUint32(s.data[16:20], slotsPerBucket)
	binary.LittleEndian.PutUint64(s.data[24:32], s.numBuckets)
	copy(s.data[saltOffset:saltOffset+saltSize], s.salt[:])
}

func isAllZeroBytes(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// DefaultTTL returns the configured TTL for reason (0 if reason must not be cached).
func (s *Store) DefaultTTL(reason Reason) time.Duration {
	if s == nil {
		return 0
	}
	switch reason {
	case ReasonNone, ReasonCSAM:
		return 0
	case ReasonUnmapped:
		return s.cfg.UnmappedTTL
	default:
		return s.cfg.RejectTTL
	}
}

func (s *Store) keyAndBucket(h protocol.InfoHash) ([16]byte, uint64) {
	raw := h.Bytes()
	var buf [saltSize + 1 + 32]byte
	copy(buf[0:saltSize], s.salt[:])
	buf[saltSize] = byte(len(raw))
	n := copy(buf[saltSize+1:], raw)
	sum := sha256.Sum256(buf[:saltSize+1+n])
	var key [16]byte
	copy(key[:], sum[0:16])
	h64 := binary.LittleEndian.Uint64(sum[16:24])
	return key, h64 % s.numBuckets
}

func unixSec(t time.Time) uint32 {
	sec := t.Unix()
	if sec <= 0 {
		return 1
	}
	if sec > int64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(sec)
}

// Contains reports whether h is currently negatively cached and unexpired at now.
func (s *Store) Contains(h protocol.InfoHash, now time.Time) (Reason, bool) {
	if s == nil || s.closed.Load() {
		return ReasonNone, false
	}
	key, bucket := s.keyAndBucket(h)
	nowSec := unixSec(now)
	stripe := &s.stripes[bucket%lockStripes]
	stripe.RLock()
	defer stripe.RUnlock()
	if s.closed.Load() {
		return ReasonNone, false
	}

	base := int64(headerSize) + int64(bucket)*int64(bucketSize)
	for i := 0; i < slotsPerBucket; i++ {
		off := base + int64(i)*slotSize
		exp := binary.LittleEndian.Uint32(s.data[off+16 : off+20])
		if exp == 0 {
			continue
		}
		if matchKey16(s.data[off:off+16], key) {
			if exp > nowSec {
				reason := Reason(s.data[off+20])
				s.hits.Add(1)
				s.metrics.ObserveLookup("hit", 1)
				return reason, true
			}
			s.expired.Add(1)
			s.metrics.ObserveLookup("expired", 1)
			return ReasonNone, false
		}
	}
	s.misses.Add(1)
	s.metrics.ObserveLookup("miss", 1)
	return ReasonNone, false
}

// Filter returns the subset of hashes NOT actively negatively cached at now,
// along with the number of hashes skipped due to active cache hits.
func (s *Store) Filter(hashes []protocol.InfoHash, now time.Time) ([]protocol.InfoHash, int) {
	if s == nil || s.closed.Load() || len(hashes) == 0 {
		return hashes, 0
	}
	nowSec := unixSec(now)
	kept := make([]protocol.InfoHash, 0, len(hashes))
	hits := 0
	misses := 0
	expired := 0

	for _, h := range hashes {
		key, bucket := s.keyAndBucket(h)
		stripe := &s.stripes[bucket%lockStripes]
		stripe.RLock()
		if s.closed.Load() {
			stripe.RUnlock()
			kept = append(kept, h)
			continue
		}
		base := int64(headerSize) + int64(bucket)*int64(bucketSize)
		foundHit := false
		foundExp := false
		for i := 0; i < slotsPerBucket; i++ {
			off := base + int64(i)*slotSize
			exp := binary.LittleEndian.Uint32(s.data[off+16 : off+20])
			if exp == 0 {
				continue
			}
			if matchKey16(s.data[off:off+16], key) {
				if exp > nowSec {
					foundHit = true
				} else {
					foundExp = true
				}
				break
			}
		}
		stripe.RUnlock()
		switch {
		case foundHit:
			hits++
		case foundExp:
			expired++
			kept = append(kept, h)
		default:
			misses++
			kept = append(kept, h)
		}
	}
	if hits > 0 {
		s.hits.Add(uint64(hits))
		s.metrics.ObserveLookup("hit", hits)
	}
	if misses > 0 {
		s.misses.Add(uint64(misses))
		s.metrics.ObserveLookup("miss", misses)
	}
	if expired > 0 {
		s.expired.Add(uint64(expired))
		s.metrics.ObserveLookup("expired", expired)
	}
	return kept, hits
}

// Put inserts or updates a negative cache entry with explicit reason and TTL.
// ReasonCSAM is never stored in negcache (CSAM hashes live solely in the
// one-way double-hash csamblocklist store so negcache never accumulates
// distinguishable CSAM slots). If ttl <= 0, the store's default TTL for reason
// is applied; if still <= 0, Put is a no-op.
func (s *Store) Put(h protocol.InfoHash, reason Reason, ttl time.Duration, now time.Time) {
	if s == nil || s.closed.Load() || reason == ReasonNone || reason == ReasonCSAM {
		return
	}
	if ttl <= 0 {
		ttl = s.DefaultTTL(reason)
	}
	if ttl <= 0 {
		return
	}
	key, bucket := s.keyAndBucket(h)
	nowSec := unixSec(now)
	expSec := unixSec(now.Add(ttl))
	if expSec <= nowSec {
		return
	}

	stripe := &s.stripes[bucket%lockStripes]
	stripe.Lock()
	defer stripe.Unlock()
	if s.closed.Load() {
		return
	}

	base := int64(headerSize) + int64(bucket)*int64(bucketSize)
	targetSlot := -1
	evicted := false
	earliestNonProtSlot := -1
	earliestNonProtExp := ^uint32(0)
	earliestAnySlot := 0
	earliestAnyExp := ^uint32(0)

	for i := 0; i < slotsPerBucket; i++ {
		off := base + int64(i)*slotSize
		exp := binary.LittleEndian.Uint32(s.data[off+16 : off+20])
		if exp == 0 {
			if targetSlot == -1 {
				targetSlot = i
			}
			continue
		}
		if matchKey16(s.data[off:off+16], key) {
			targetSlot = i
			break
		}
		if exp <= nowSec {
			if targetSlot == -1 {
				targetSlot = i
			}
			continue
		}
		slotReason := Reason(s.data[off+20])
		if !IsProtectedReason(slotReason) && exp < earliestNonProtExp {
			earliestNonProtExp = exp
			earliestNonProtSlot = i
		}
		if exp < earliestAnyExp {
			earliestAnyExp = exp
			earliestAnySlot = i
		}
	}

	if targetSlot == -1 {
		// Prefer evicting non-protected reasons ahead of protected safety/privacy reasons.
		// Never allow a non-protected write to evict a protected safety/privacy slot.
		if earliestNonProtSlot != -1 {
			targetSlot = earliestNonProtSlot
		} else if IsProtectedReason(reason) {
			targetSlot = earliestAnySlot
		} else {
			s.evictions.Add(1)
			s.metrics.ObserveEviction(1)
			return
		}
		evicted = true
	}

	off := base + int64(targetSlot)*slotSize
	copy(s.data[off:off+16], key[:])
	binary.LittleEndian.PutUint32(s.data[off+16:off+20], expSec)
	s.data[off+20] = byte(reason)
	s.data[off+21] = 0
	s.data[off+22] = 0
	s.data[off+23] = 0

	s.writes.Add(1)
	s.metrics.ObserveWrite(reason, 1)
	if evicted {
		s.evictions.Add(1)
		s.metrics.ObserveEviction(1)
	}
}

// PutBatch inserts multiple entries cleanly.
func (s *Store) PutBatch(entries []Entry, now time.Time) {
	if s == nil || s.closed.Load() {
		return
	}
	for _, e := range entries {
		s.Put(e.Hash, e.Reason, e.TTL, now)
	}
}

// Delete removes h from the negative cache (for example, if explicitly admitted
// via a manual override or import).
func (s *Store) Delete(h protocol.InfoHash) bool {
	if s == nil || s.closed.Load() {
		return false
	}
	key, bucket := s.keyAndBucket(h)
	stripe := &s.stripes[bucket%lockStripes]
	stripe.Lock()
	defer stripe.Unlock()
	if s.closed.Load() {
		return false
	}

	base := int64(headerSize) + int64(bucket)*int64(bucketSize)
	for i := 0; i < slotsPerBucket; i++ {
		off := base + int64(i)*slotSize
		exp := binary.LittleEndian.Uint32(s.data[off+16 : off+20])
		if exp == 0 {
			continue
		}
		if matchKey16(s.data[off:off+16], key) {
			clear(s.data[off : off+slotSize])
			return true
		}
	}
	return false
}

// SeedFromReader reads newline-delimited hex infohashes (40-hex v1 or 64-hex v2)
// and inserts them with the given reason and TTL. Blank lines and '#' comments are skipped.
func (s *Store) SeedFromReader(r io.Reader, reason Reason, ttl time.Duration, now time.Time) (int64, error) {
	if s == nil {
		return 0, errors.New("negcache: store is nil")
	}
	if reason == ReasonCSAM {
		return 0, errors.New("negcache: ReasonCSAM must not be persisted in negcache; use csam_local_observations")
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var count int64
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Allow optional tab/space-separated trailing fields (e.g. TSV dumps).
		if idx := strings.IndexAny(line, " \t,"); idx > 0 {
			line = line[:idx]
		}
		line = strings.TrimPrefix(line, "\\x")
		raw, err := hex.DecodeString(line)
		if err != nil {
			continue
		}
		var h protocol.InfoHash
		switch len(raw) {
		case 20:
			var id protocol.ID
			copy(id[:], raw)
			h = protocol.InfoHashV1(id)
		case 32:
			var v2 [32]byte
			copy(v2[:], raw)
			h = protocol.InfoHashV2(v2)
		default:
			continue
		}
		s.Put(h, reason, ttl, now)
		count++
	}
	if err := scanner.Err(); err != nil {
		return count, fmt.Errorf("negcache: scan: %w", err)
	}
	return count, s.Sync()
}

// IsProtectedReason reports whether reason represents a safety, privacy, or
// policy block that must NEVER be cleared by selective family-expansion purges.
func IsProtectedReason(reason Reason) bool {
	switch reason {
	case ReasonPrivate, ReasonCSAM, ReasonNamePolicy, ReasonAdult, ReasonJunkMalware:
		return true
	default:
		return false
	}
}

// PurgeReasons atomically zeroes all slots matching any reason in reasons (and
// optionally with expiry >= minExpiry when !minExpiry.IsZero()) while refusing
// to purge protected safety/privacy reasons (private, csam, name_policy, adult,
// junk_malware).
func (s *Store) PurgeReasons(reasons []Reason, minExpiry time.Time) (int64, error) {
	if s == nil || s.closed.Load() {
		return 0, errors.New("negcache: store is nil or closed")
	}
	if len(reasons) == 0 {
		return 0, errors.New("negcache: at least one reason is required")
	}
	var want [256]bool
	for _, r := range reasons {
		if r < ReasonPrivate || r > ReasonLegacyPruned {
			return 0, fmt.Errorf("negcache: invalid reason %d", r)
		}
		if IsProtectedReason(r) {
			return 0, fmt.Errorf("negcache: refusing to purge protected reason %q", r.String())
		}
		want[r] = true
	}
	var minExpSec uint32
	if !minExpiry.IsZero() {
		minExpSec = unixSec(minExpiry)
	}
	var purged int64
	for stripeIdx := uint64(0); stripeIdx < lockStripes; stripeIdx++ {
		stripe := &s.stripes[stripeIdx]
		stripe.Lock()
		if s.closed.Load() {
			stripe.Unlock()
			return purged, errors.New("negcache: store closed during purge")
		}
		for b := stripeIdx; b < s.numBuckets; b += lockStripes {
			base := int64(headerSize) + int64(b)*int64(bucketSize)
			for i := 0; i < slotsPerBucket; i++ {
				off := base + int64(i)*slotSize
				exp := binary.LittleEndian.Uint32(s.data[off+16 : off+20])
				if exp == 0 {
					continue
				}
				if !want[s.data[off+20]] {
					continue
				}
				if minExpSec > 0 && exp < minExpSec {
					continue
				}
				clear(s.data[off : off+slotSize])
				purged++
			}
		}
		stripe.Unlock()
	}
	return purged, s.Sync()
}

// PurgeForFamilyExpansion clears only the non-safety negative-cache reasons
// eligible for recrawl when enabling a new media family ("book", "game_rom",
// or "game_pc"). Protected safety/privacy reasons are never cleared.
// Because game_rom still forbids every dangerousMediaExt, only game_pc clears
// ReasonUnsafePayload.
func (s *Store) PurgeForFamilyExpansion(family string, minExpiry time.Time) (int64, error) {
	switch strings.ToLower(strings.TrimSpace(family)) {
	case "book", "game_rom":
		return s.PurgeReasons([]Reason{ReasonNoAllowedMedia, ReasonScopeExcluded}, minExpiry)
	case "game_pc":
		return s.PurgeReasons([]Reason{ReasonNoAllowedMedia, ReasonScopeExcluded, ReasonUnsafePayload}, minExpiry)
	default:
		return 0, fmt.Errorf("negcache: unsupported family expansion %q", family)
	}
}

// PurgeReason zeroes all slots matching reason (and optionally with expiry >= minExpiry
// when !minExpiry.IsZero()) while preserving every other cached reason, then syncs the
// backing mmap file. Intended for targeted recovery after a rule bug without dropping
// unrelated negative-cache entries.
func (s *Store) PurgeReason(reason Reason, minExpiry time.Time) (int64, error) {
	if s == nil || s.closed.Load() {
		return 0, errors.New("negcache: store is nil or closed")
	}
	if reason == ReasonNone {
		return 0, errors.New("negcache: reason must not be none")
	}
	if IsProtectedReason(reason) {
		return 0, fmt.Errorf("negcache: refusing to purge protected reason %q", reason.String())
	}
	var minExpSec uint32
	if !minExpiry.IsZero() {
		minExpSec = unixSec(minExpiry)
	}
	var purged int64
	for stripeIdx := uint64(0); stripeIdx < lockStripes; stripeIdx++ {
		stripe := &s.stripes[stripeIdx]
		stripe.Lock()
		if s.closed.Load() {
			stripe.Unlock()
			return purged, errors.New("negcache: store closed during purge")
		}
		for b := stripeIdx; b < s.numBuckets; b += lockStripes {
			base := int64(headerSize) + int64(b)*int64(bucketSize)
			for i := 0; i < slotsPerBucket; i++ {
				off := base + int64(i)*slotSize
				exp := binary.LittleEndian.Uint32(s.data[off+16 : off+20])
				if exp == 0 {
					continue
				}
				if Reason(s.data[off+20]) != reason {
					continue
				}
				if minExpSec > 0 && exp < minExpSec {
					continue
				}
				clear(s.data[off : off+slotSize])
				purged++
			}
		}
		stripe.Unlock()
	}
	return purged, s.Sync()
}

// ReasonCounts scans the table and returns active (unexpired at now) slot counts
// partitioned by Reason alongside the total expired-but-unreclaimed slot count.
func (s *Store) ReasonCounts(now time.Time) (map[Reason]int64, int64) {
	active := make(map[Reason]int64)
	if s == nil || s.closed.Load() {
		return active, 0
	}
	nowSec := unixSec(now)
	var expired int64
	for stripeIdx := uint64(0); stripeIdx < lockStripes; stripeIdx++ {
		stripe := &s.stripes[stripeIdx]
		stripe.RLock()
		if s.closed.Load() {
			stripe.RUnlock()
			return active, expired
		}
		for b := stripeIdx; b < s.numBuckets; b += lockStripes {
			base := int64(headerSize) + int64(b)*int64(bucketSize)
			for i := 0; i < slotsPerBucket; i++ {
				off := base + int64(i)*slotSize
				exp := binary.LittleEndian.Uint32(s.data[off+16 : off+20])
				if exp == 0 {
					continue
				}
				if exp <= nowSec {
					expired++
					continue
				}
				active[Reason(s.data[off+20])]++
			}
		}
		stripe.RUnlock()
	}
	return active, expired
}

// Sync flushes dirty mmap pages to storage safely under mmapMu.
func (s *Store) Sync() error {
	if s == nil {
		return nil
	}
	s.mmapMu.RLock()
	defer s.mmapMu.RUnlock()
	if !s.mmapped || s.closed.Load() || s.data == nil {
		return nil
	}
	return unix.Msync(s.data, unix.MS_SYNC)
}

// Close flushes and unmaps the backing file. Safe to call multiple times.
func (s *Store) Close() error {
	if s == nil || !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	// Acquire mmapMu and every stripe exclusively so no concurrent reader,
	// writer, or Sync call dereferences s.data after munmap.
	s.mmapMu.Lock()
	for i := range s.stripes {
		s.stripes[i].Lock()
	}
	var firstErr error
	if s.mmapped && s.data != nil {
		if err := unix.Msync(s.data, unix.MS_SYNC); err != nil && firstErr == nil {
			firstErr = err
		}
		if err := unix.Munmap(s.data); err != nil && firstErr == nil {
			firstErr = err
		}
		s.data = nil
		s.mmapped = false
	}
	if s.file != nil {
		if err := s.file.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		s.file = nil
	}
	for i := range s.stripes {
		s.stripes[i].Unlock()
	}
	s.mmapMu.Unlock()
	return firstErr
}

// Stats returns a point-in-time snapshot of geometry and counters.
func (s *Store) Stats() Stats {
	if s == nil {
		return Stats{}
	}
	return Stats{
		Enabled:   true,
		Path:      s.cfg.Path,
		Buckets:   s.numBuckets,
		Slots:     s.numBuckets * slotsPerBucket,
		SizeBytes: int64(headerSize) + int64(s.numBuckets)*int64(bucketSize),
		Hits:      s.hits.Load(),
		Misses:    s.misses.Load(),
		Expired:   s.expired.Load(),
		Writes:    s.writes.Load(),
		Evictions: s.evictions.Load(),
	}
}

func matchKey16(slot []byte, key [16]byte) bool {
	return binary.LittleEndian.Uint64(slot[0:8]) == binary.LittleEndian.Uint64(key[0:8]) &&
		binary.LittleEndian.Uint64(slot[8:16]) == binary.LittleEndian.Uint64(key[8:16])
}
