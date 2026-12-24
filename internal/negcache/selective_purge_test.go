package negcache

import (
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/stretchr/testify/require"
)

func makeTestHash(b byte) protocol.InfoHash {
	var id protocol.ID
	id[0] = b
	id[19] = b
	return protocol.InfoHashV1(id)
}

func TestSelectivePurgeForFamilyExpansionPreservesProtectedSafetyReasons(t *testing.T) {
	store, err := Open(Config{
		Enabled:     true,
		MaxEntries:  8192,
		RejectTTL:   90 * 24 * time.Hour,
		UnmappedTTL: 14 * 24 * time.Hour,
	}, nil)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	now := time.Now()
	allReasons := []struct {
		id     byte
		reason Reason
	}{
		{1, ReasonPrivate},
		{2, ReasonCSAM},
		{3, ReasonNamePolicy},
		{4, ReasonNoAllowedMedia},
		{5, ReasonUnsafePayload},
		{6, ReasonAdult},
		{7, ReasonJunkMalware},
		{8, ReasonNonEnglish},
		{9, ReasonScopeExcluded},
		{10, ReasonUnmapped},
	}
	for _, tc := range allReasons {
		store.Put(makeTestHash(tc.id), tc.reason, 0, now)
	}

	// Refuses to purge ANY protected safety/privacy reason directly via PurgeReasons or PurgeReason.
	for _, protected := range []Reason{ReasonPrivate, ReasonCSAM, ReasonNamePolicy, ReasonAdult, ReasonJunkMalware} {
		require.True(t, IsProtectedReason(protected))
		_, err := store.PurgeReasons([]Reason{protected}, time.Time{})
		require.Error(t, err, "must refuse purging protected reason %s", protected)
		_, err = store.PurgeReason(protected, time.Time{})
		require.Error(t, err, "PurgeReason must also refuse purging protected reason %s", protected)
	}

	// ReasonCSAM is never stored in negcache.bin (lives exclusively in csamblocklist).
	_, csamHit := store.Contains(makeTestHash(2), now)
	require.False(t, csamHit, "ReasonCSAM must never be persisted in negcache")

	// Ebook expansion clears ONLY no_allowed_media and scope_excluded.
	purgedBook, err := store.PurgeForFamilyExpansion("book", time.Time{})
	require.NoError(t, err)
	require.Equal(t, int64(2), purgedBook)

	for _, cleared := range []byte{4, 9} {
		_, hit := store.Contains(makeTestHash(cleared), now)
		require.False(t, hit, "reason %d should be purged for book expansion", cleared)
	}
	for _, kept := range []byte{1, 3, 5, 6, 7, 8, 10} {
		_, hit := store.Contains(makeTestHash(kept), now)
		require.True(t, hit, "reason %d must remain after book expansion", kept)
	}

	// Re-seed cleared entries, then verify game_rom expansion clears ONLY no_allowed_media and scope_excluded
	// (preserving ReasonUnsafePayload since game_rom still forbids every dangerousMediaExt).
	store.Put(makeTestHash(4), ReasonNoAllowedMedia, 0, now)
	store.Put(makeTestHash(9), ReasonScopeExcluded, 0, now)

	purgedROM, err := store.PurgeForFamilyExpansion("game_rom", time.Time{})
	require.NoError(t, err)
	require.Equal(t, int64(2), purgedROM)

	for _, cleared := range []byte{4, 9} {
		_, hit := store.Contains(makeTestHash(cleared), now)
		require.False(t, hit, "reason %d should be purged for game_rom expansion", cleared)
	}
	for _, kept := range []byte{1, 3, 5, 6, 7, 8, 10} {
		_, hit := store.Contains(makeTestHash(kept), now)
		require.True(t, hit, "reason %d must remain after game_rom expansion", kept)
	}

	// Re-seed and verify opt-in game_pc expansion clears no_allowed_media, scope_excluded, and unsafe_payload,
	// while still preserving every protected safety/privacy reason.
	store.Put(makeTestHash(4), ReasonNoAllowedMedia, 0, now)
	store.Put(makeTestHash(9), ReasonScopeExcluded, 0, now)
	purgedPC, err := store.PurgeForFamilyExpansion("game_pc", time.Time{})
	require.NoError(t, err)
	require.Equal(t, int64(3), purgedPC)
	for _, cleared := range []byte{4, 5, 9} {
		_, hit := store.Contains(makeTestHash(cleared), now)
		require.False(t, hit, "reason %d should be purged for game_pc expansion", cleared)
	}
	for _, protected := range []byte{1, 3, 6, 7, 8, 10} {
		_, hit := store.Contains(makeTestHash(protected), now)
		require.True(t, hit, "protected/unrelated reason %d must remain after game_pc expansion", protected)
	}

	// Unknown reason enum & unknown family both fail closed.
	_, err = store.PurgeReasons([]Reason{Reason(99)}, time.Time{})
	require.Error(t, err)
	_, err = store.PurgeForFamilyExpansion("unknown_family", time.Time{})
	require.Error(t, err)
}
