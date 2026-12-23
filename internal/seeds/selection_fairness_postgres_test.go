package seeds

// Owned PostgreSQL regression for the released selector. It starts no worker,
// scraper, DHT client or provider. Only the disposable seedsTestPool is written.

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/stretchr/testify/require"
)

func TestPostgresSelectStaleRechecksUnderContinuousNewBacklog(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := seedsTestPool(t)
	names, err := namepolicy.New(namepolicy.Config{Enabled: true})
	require.NoError(t, err)
	store := NewStore(lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }), names)
	add := func(id uint32, name string, private, stale bool) []byte {
		t.Helper()
		hash := make([]byte, 20)
		binary.BigEndian.PutUint32(hash[16:], id)
		_, err := pool.Exec(ctx, `insert into torrents(info_hash,name,private) values($1,$2,$3)`, hash, name, private)
		require.NoError(t, err)
		if stale {
			_, err = pool.Exec(ctx, `insert into torrent_tracker_seeds(info_hash,tracker_known,seeders,leechers,checked_at,last_positive_at) values($1,true,1,0,now()-interval '48 hours',now()-interval '48 hours')`, hash)
			require.NoError(t, err)
		}
		return hash
	}
	old := map[string]bool{}
	for i, tag := range []string{"wanted:fixture", "manual:fixture", "reference:fixture"} {
		h := add(uint32(i+1), "Synthetic.Recheck.Release", false, true)
		old[string(h)] = true
		_, err := pool.Exec(ctx, `insert into torrent_tags(info_hash,name) values($1,$2)`, h, tag)
		require.NoError(t, err)
	}
	// Both partitions must retain the current shared name/privacy/ANY-XXX guards.
	blocked := [][]byte{
		add(10, "Synthetic.Private.Release", true, true),
		add(11, "Synthetic.电影.Release", false, false),
		add(12, "Synthetic.Classified.Release", false, true),
		add(13, "Synthetic.QB.Release", false, false),
		add(14, "Synthetic.Tag.Release", false, true),
		add(15, "Synthetic.Canonical.Release", false, false),
	}
	_, err = pool.Exec(ctx, `insert into torrent_contents(id,info_hash,content_type) values('synthetic-xxx',$1,'xxx')`, blocked[2])
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `insert into label_evidence(info_hash,source,category) values($1,$2,$3)`, blocked[3], " QBittorrent\u00a0", " BitGrab\t")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `insert into torrent_tags(info_hash,name) values($1,'bitgrab:fixture')`, blocked[4])
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `insert into torrent_canonical_labels(info_hash,category) values($1,'private')`, blocked[5])
	require.NoError(t, err)

	const batch = 4
	next := uint32(100)
	addNewBatch := func() {
		for i := 0; i < batch; i++ {
			add(next, "Synthetic.New.Release", false, false)
			next++
		}
	}
	addNewBatch()
	revisited := map[string]bool{}
	for cycle := 0; cycle < 3; cycle++ {
		selected, err := store.SelectStale(ctx, 24*time.Hour, batch)
		require.NoError(t, err)
		require.Len(t, selected, batch)
		unique := map[string]bool{}
		outcomes := map[string]*ScrapeOutcome{}
		for _, h := range selected {
			require.False(t, unique[string(h)], "selector duplicated a hash")
			unique[string(h)] = true
			for _, denied := range blocked {
				require.NotEqual(t, string(denied), string(h), "selection bypassed current admission")
			}
			if old[string(h)] {
				revisited[string(h)] = true
			}
			outcomes[string(h)] = &ScrapeOutcome{TrackerKnown: true, Seeders: 1}
		}
		// Simulate successful persistence using the real writer, without a packet.
		_, _, err = store.Persist(ctx, selected, outcomes)
		require.NoError(t, err)
		addNewBatch()
	}
	require.Equal(t, 3, len(revisited), "never-checked backlog starved previously checked public rows across three completed cycles")
}

func TestPostgresSelectStaleReturnsUnusedClassCapacity(t *testing.T) {
	for _, tc := range []struct {
		name                string
		never, stale, limit int
		wantTotal, wantOld  int
	}{
		{"only_never", 6, 0, 4, 4, 0},
		{"only_stale", 0, 6, 4, 4, 4},
		{"one_stale", 6, 1, 4, 4, 1},
		{"one_never", 1, 6, 4, 4, 3},
		{"odd_batch", 6, 6, 5, 5, 2},
		{"single_preserves_priority", 6, 6, 1, 1, 0},
		{"short_catalogue", 1, 1, 4, 2, 1},
		{"zero_limit", 6, 6, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			pool := seedsTestPool(t)
			store := NewStore(lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }))
			old := map[string]bool{}
			for i := 0; i < tc.never+tc.stale; i++ {
				hash := make([]byte, 20)
				binary.BigEndian.PutUint32(hash[16:], uint32(i+1))
				_, err := pool.Exec(ctx, `insert into torrents(info_hash) values($1)`, hash)
				require.NoError(t, err)
				if i >= tc.never {
					old[string(hash)] = true
					_, err = pool.Exec(ctx, `insert into torrent_tracker_seeds(info_hash,checked_at) values($1,now()-interval '48 hours')`, hash)
					require.NoError(t, err)
				}
			}
			selected, err := store.SelectStale(ctx, 24*time.Hour, tc.limit)
			require.NoError(t, err)
			require.Len(t, selected, tc.wantTotal)
			unique, oldCount := map[string]bool{}, 0
			for _, hash := range selected {
				require.False(t, unique[string(hash)])
				unique[string(hash)] = true
				if old[string(hash)] {
					oldCount++
				}
			}
			require.Equal(t, tc.wantOld, oldCount)
		})
	}
}

func TestPostgresSelectStaleRejectsNegativeBatchAndSkipsFresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := seedsTestPool(t)
	store := NewStore(lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }))
	hash := make([]byte, 20)
	_, err := pool.Exec(ctx, `insert into torrents(info_hash) values($1)`, hash)
	require.NoError(t, err)
	_, err = store.SelectStale(ctx, 24*time.Hour, -1)
	require.Error(t, err)
	_, err = pool.Exec(ctx, `insert into torrent_tracker_seeds(info_hash,checked_at) values($1,now())`, hash)
	require.NoError(t, err)
	selected, err := store.SelectStale(ctx, 24*time.Hour, 4)
	require.NoError(t, err)
	require.Empty(t, selected)
}

func TestPostgresSelectStaleKeysetCursorSkipsStuckExcludedAndPrioritizesPayloadApproved(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := seedsTestPool(t)
	_, err := pool.Exec(ctx, `create table if not exists processor_payload_reviews (
		info_hash bytea primary key,
		approved boolean not null,
		expires_at timestamptz not null
	)`)
	require.NoError(t, err)

	store := NewStore(lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }))
	makeHash := func(id uint32) []byte {
		h := make([]byte, 20)
		binary.BigEndian.PutUint32(h[16:], id)
		return h
	}

	// Insert 10 permanently excluded private rows at the very oldest timestamp,
	// plus 6 public stale rows after them, plus 1 payload-approved stale row
	// with a much newer hash ID that would normally wait behind the others.
	for i := uint32(1); i <= 10; i++ {
		h := makeHash(i)
		_, err = pool.Exec(ctx, `insert into torrents(info_hash,name,private) values($1,'Private.Stuck',true)`, h)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `insert into torrent_tracker_seeds(info_hash,checked_at) values($1,now()-interval '720 hours')`, h)
		require.NoError(t, err)
	}
	for i := uint32(20); i < 26; i++ {
		h := makeHash(i)
		_, err = pool.Exec(ctx, `insert into torrents(info_hash,name,private) values($1,'Public.Stale',false)`, h)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `insert into torrent_tracker_seeds(info_hash,checked_at) values($1,now()-interval '48 hours' + make_interval(mins => $2))`, h, int(i))
		require.NoError(t, err)
	}
	prioHash := makeHash(9999)
	_, err = pool.Exec(ctx, `insert into torrents(info_hash,name,private) values($1,'Approved.Priority.Movie',false)`, prioHash)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `insert into torrent_tracker_seeds(info_hash,checked_at) values($1,now()-interval '30 hours')`, prioHash)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `insert into processor_payload_reviews(info_hash,approved,expires_at) values($1,true,now()+interval '7 days')`, prioHash)
	require.NoError(t, err)

	// Cycle 1: limit=4 must include prioHash first AND advance recheckCursor.
	batch1, err := store.SelectStale(ctx, 24*time.Hour, 4)
	require.NoError(t, err)
	require.Len(t, batch1, 4)
	foundPrio := false
	seen := map[string]bool{}
	for _, h := range batch1 {
		if string(h) == string(prioHash) {
			foundPrio = true
		}
		seen[string(h)] = true
	}
	require.True(t, foundPrio, "payload-approved stale torrent must be prioritized in batch1")
	// Persist prioHash as fresh so cycle 2 advances through the remaining stale rows via keyset cursor.
	_, _, err = store.Persist(ctx, [][]byte{prioHash}, map[string]*ScrapeOutcome{
		string(prioHash): {TrackerKnown: true, Seeders: 5},
	})
	require.NoError(t, err)

	// Cycle 2 (without persisting the first 3 public stale rows): keyset cursor
	// must advance to the remaining 3 distinct stale rows before wrapping.
	batch2, err := store.SelectStale(ctx, 24*time.Hour, 4)
	require.NoError(t, err)
	require.Len(t, batch2, 4)
	newInBatch2 := 0
	for _, h := range batch2 {
		if !seen[string(h)] {
			newInBatch2++
		}
	}
	require.Equal(t, 3, newInBatch2, "keyset cursor must advance to the 3 unseen tail stale rows before wrapping")
}

func TestPostgresSweepFindsDueRowsAcrossWindowsAndResumes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := seedsTestPool(t)
	defer func(n int) { minSweepWindow = n }(minSweepWindow)
	minSweepWindow = 0 // a limit of 1 then reads 20 rows at a time
	_, err := pool.Exec(ctx, `insert into torrents(info_hash) select decode(lpad(to_hex(i),40,'0'),'hex') from generate_series(1,100) i`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `insert into torrent_tracker_seeds(info_hash,checked_at)
 select info_hash, now() - case when get_byte(info_hash,19) in (45,46,99) then interval '48 hours' else interval '1 hour' end from torrents`)
	require.NoError(t, err)
	store := NewStore(lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }))
	var cursor []byte
	var got []int
	for range 4 {
		hashes, next, err := store.sweep(ctx, pool, recheckLane(24*time.Hour), 1, cursor, map[string]struct{}{})
		require.NoError(t, err)
		require.Len(t, hashes, 1)
		got = append(got, int(hashes[0][19]))
		cursor = next
	}
	require.Equal(t, []int{45, 46, 99, 45}, got)
	_, err = pool.Exec(ctx, `update torrent_tracker_seeds set checked_at=now()`)
	require.NoError(t, err)
	hashes, _, err := store.sweep(ctx, pool, recheckLane(24*time.Hour), 1, cursor, map[string]struct{}{})
	require.NoError(t, err)
	require.Empty(t, hashes, "a full lap without due rows ends")
}
