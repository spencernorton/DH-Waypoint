package seeds

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/anacrolix/torrent/types/infohash"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/evidence/liveness"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func seedsTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN for disposable PostgreSQL coverage")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("seeds_test_%d", time.Now().UnixNano())
	_, err = admin.Exec(ctx, `create schema `+pgx.Identifier{schema}.Sanitize())
	require.NoError(t, err)
	require.NoError(t, admin.Close(ctx))
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		pool.Close()
		conn, e := pgx.Connect(context.Background(), dsn)
		if e == nil {
			_, _ = conn.Exec(context.Background(), `drop schema `+pgx.Identifier{schema}.Sanitize()+` cascade`)
			_ = conn.Close(context.Background())
		}
	})
	_, err = pool.Exec(ctx, `create table torrents(info_hash bytea primary key,info_hash_v2 bytea,name text not null default 'Synthetic.Allowed.Release',private boolean not null default false,created_at timestamptz not null default now());
create table torrent_tracker_seeds(info_hash bytea primary key,tracker_known boolean,seeders int,leechers int,completed int,best_tracker text,checked_at timestamptz,peak_seeders int,prev_seeders int,last_positive_at timestamptz);
create table torrents_torrent_sources(source text,info_hash bytea,seeders int,leechers int,created_at timestamptz,updated_at timestamptz,primary key(source,info_hash));
create table torrent_liveness(info_hash bytea primary key,status text,last_qb_state text,suspect_first_seen_at timestamptz,suspect_observations int default 0,last_observed_at timestamptz,blacklisted_at timestamptz,next_revalidate_at timestamptz,alive_source text,updated_at timestamptz);
create table label_evidence(info_hash bytea,source text,category text);
create table torrent_canonical_labels(info_hash bytea,category text);
create table torrent_tags(info_hash bytea references torrents(info_hash),name text);
create table torrent_contents(id text primary key,info_hash bytea references torrents(info_hash),content_type text,seeders int,leechers int);
create table processor_publication_holds(info_hash bytea primary key,held boolean not null default true,reason text not null default '',request_id text not null default '');
create table processor_exclusions(info_hash bytea,job_id text,processor_id text,reason text,binding jsonb);
create table torrent_verdict_state(info_hash bytea primary key,verdict text not null,mechanism text not null default '');`)
	require.NoError(t, err)
	return pool
}

func TestPostgresLeechersPositiveHistoryAndCoverage(t *testing.T) {
	ctx := context.Background()
	pool := seedsTestPool(t)
	store := NewStore(lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }))
	hash := []byte("synthetic-swarm-0001")
	_, err := pool.Exec(ctx, `insert into torrents(info_hash) values($1)`, hash)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `insert into torrent_liveness(info_hash,status) values($1,'dead')`, hash)
	require.NoError(t, err)
	persist := func(outcome *ScrapeOutcome) {
		t.Helper()
		_, _, err = store.Persist(ctx, [][]byte{hash}, map[string]*ScrapeOutcome{string(hash): outcome})
		require.NoError(t, err)
	}
	readPositive := func() (checked time.Time, positive *time.Time) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `select checked_at,last_positive_at from torrent_tracker_seeds where info_hash=$1`, hash).Scan(&checked, &positive))
		return
	}
	// Both insert and conflict-update paths must retain a leechers-only
	// positive, using the same definition as ScrapeOutcome.Positive().
	persist(&ScrapeOutcome{TrackerKnown: true, Leechers: 1})
	checked, positive := readPositive()
	require.NotNil(t, positive)
	require.Equal(t, checked, *positive)
	old := checked.Add(-48 * time.Hour)
	_, err = pool.Exec(ctx, `update torrent_tracker_seeds set last_positive_at=$2 where info_hash=$1`, hash, old)
	require.NoError(t, err)
	persist(&ScrapeOutcome{TrackerKnown: true, Leechers: 2})
	checked, positive = readPositive()
	require.NotNil(t, positive)
	require.Equal(t, checked, *positive)
	require.True(t, positive.After(old))
	ledger, known, live, err := store.CoverageCounts(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), ledger)
	require.Equal(t, int64(1), known)
	require.Equal(t, int64(1), live)
	anchor := *positive
	for _, outcome := range []*ScrapeOutcome{
		{TrackerKnown: true, Completed: 3}, // known zero
		{},                                 // unknown / failed coverage
	} {
		persist(outcome)
		_, positive = readPositive()
		require.NotNil(t, positive)
		require.Equal(t, anchor, *positive)
		_, _, live, err = store.CoverageCounts(ctx)
		require.NoError(t, err)
		require.Zero(t, live)
	}
	var status string
	require.NoError(t, pool.QueryRow(ctx, `select status from torrent_liveness where info_hash=$1`, hash).Scan(&status))
	require.Equal(t, "dead", status)
}

func seedRunnerWithSeededRow(t *testing.T, pool *pgxpool.Pool, trackerURLs []string) *Runner {
	t.Helper()
	cfg := NewDefaultConfig()
	cfg.BatchSize = 16
	cfg.MinRescrapeAge = time.Hour
	cfg.Concurrency = len(trackerURLs)
	cfg.PerTrackerInterval = 0
	cfg.ScrapeTimeout = 2 * time.Second
	cfg.TrackerUrls = trackerURLs
	lp := lazy.New(func() (*pgxpool.Pool, error) { return pool, nil })
	return NewRunner(cfg, lp, nil, nil, zap.NewNop().Sugar())
}

func insertStaleSeededTorrent(t *testing.T, pool *pgxpool.Pool, id uint32, seeders int) []byte {
	t.Helper()
	ctx := context.Background()
	h := make([]byte, 20)
	binary.BigEndian.PutUint32(h[16:], id)
	_, err := pool.Exec(ctx, `insert into torrents(info_hash,name,private,created_at) values($1,$2,false,now()-interval '72 hours')`, h, fmt.Sprintf("Synthetic.Release.%d", id))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `insert into torrent_contents(id,info_hash,content_type,seeders,leechers) values($1,$2,'movie',$3,1)`, fmt.Sprintf("c-%d", id), h, seeders)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `insert into torrent_tracker_seeds(info_hash,tracker_known,seeders,leechers,completed,best_tracker,checked_at,peak_seeders,last_positive_at)
 values($1,true,$2,1,5,'udp://prior:1337',now()-interval '48 hours',$2,now()-interval '48 hours')`, h, seeders)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `insert into torrents_torrent_sources(source,info_hash,seeders,leechers,created_at,updated_at)
 values('tracker',$1,$2,1,now()-interval '48 hours',now()-interval '48 hours')`, h, seeders)
	require.NoError(t, err)
	return h
}

func TestPostgresOfflineCircuitBreakerPreservesExistingSeeders(t *testing.T) {
	ctx := context.Background()
	pool := seedsTestPool(t)
	h := insertStaleSeededTorrent(t, pool, 1, 42)
	trackers := []string{"udp://t1.invalid:80", "udp://t2.invalid:80", "udp://t3.invalid:80"}
	r := seedRunnerWithSeededRow(t, pool, trackers)
	r.scraper.scrape = func(context.Context, string, []infohash.T) ([]scrapeItem, error) {
		return nil, errors.New("network unreachable")
	}

	start := r.store.cursors
	require.NotEqual(t, start, NewStore(nil).cursors, "a restart must not always begin at the same hash")
	st, err := r.RunBatch(ctx, true)
	require.ErrorIs(t, err, ErrAllTrackersUnreachable)
	require.Equal(t, start, r.store.cursors, "unchecked hashes must not wait for the next lap")
	require.Zero(t, st.RespondedTrackers)
	require.Zero(t, st.SourcesCleared)
	require.Zero(t, st.SourcesUpserted)

	var ledgerKnown bool
	var ledgerSeeders, sourceSeeders, contentSeeders int
	require.NoError(t, pool.QueryRow(ctx, `select tracker_known,seeders from torrent_tracker_seeds where info_hash=$1`, h).Scan(&ledgerKnown, &ledgerSeeders))
	require.True(t, ledgerKnown)
	require.Equal(t, 42, ledgerSeeders)
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrents_torrent_sources where source='tracker' and info_hash=$1`, h).Scan(&sourceSeeders))
	require.Equal(t, 42, sourceSeeders)
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrent_contents where info_hash=$1`, h).Scan(&contentSeeders))
	require.Equal(t, 42, contentSeeders)
}

func TestPostgresQuorumProtectionPreservesUnknownWhileUpsertingKnown(t *testing.T) {
	ctx := context.Background()
	pool := seedsTestPool(t)
	hPos := insertStaleSeededTorrent(t, pool, 1, 10)
	hZero := insertStaleSeededTorrent(t, pool, 2, 15)
	hUnk := insertStaleSeededTorrent(t, pool, 3, 77)

	trackers := []string{"udp://t1.invalid:80", "udp://t2.invalid:80", "udp://t3.invalid:80"}
	r := seedRunnerWithSeededRow(t, pool, trackers)
	r.scraper.scrape = func(_ context.Context, trackerURL string, chunk []infohash.T) ([]scrapeItem, error) {
		if trackerURL != "udp://t1.invalid:80" {
			return nil, errors.New("tracker offline")
		}
		items := make([]scrapeItem, len(chunk))
		for i, ih := range chunk {
			switch string(ih[:]) {
			case string(hPos):
				items[i] = scrapeItem{Seeders: 25, Leechers: 3, Completed: 100}
			case string(hZero):
				items[i] = scrapeItem{Seeders: 0, Leechers: 0, Completed: 9}
			default:
				items[i] = scrapeItem{} // unknown to t1
			}
		}
		return items, nil
	}

	st, err := r.RunBatch(ctx, true)
	require.NoError(t, err)
	require.Equal(t, 1, st.RespondedTrackers)
	require.Equal(t, 2, st.SourcesUpserted)
	require.Zero(t, st.SourcesCleared, "1 of 3 responding trackers must not clear unknown tracker sources")

	var posSeeders, zeroSeeders, unkSourceSeeders, unkContentSeeders int
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrent_contents where info_hash=$1`, hPos).Scan(&posSeeders))
	require.Equal(t, 25, posSeeders)
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrent_contents where info_hash=$1`, hZero).Scan(&zeroSeeders))
	require.Equal(t, 0, zeroSeeders)
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrents_torrent_sources where source='tracker' and info_hash=$1`, hUnk).Scan(&unkSourceSeeders))
	require.Equal(t, 77, unkSourceSeeders, "unknown hash must keep existing tracker source row under degraded quorum")
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrent_contents where info_hash=$1`, hUnk).Scan(&unkContentSeeders))
	require.Equal(t, 77, unkContentSeeders, "unknown hash must keep denormalized seeders under degraded quorum")
}

func TestPostgresHealthyCyclePersistsAndClearsUnknown(t *testing.T) {
	ctx := context.Background()
	pool := seedsTestPool(t)
	hPos := insertStaleSeededTorrent(t, pool, 1, 10)
	hZero := insertStaleSeededTorrent(t, pool, 2, 15)
	hUnk := insertStaleSeededTorrent(t, pool, 3, 77)

	trackers := []string{"udp://t1.invalid:80", "udp://t2.invalid:80", "udp://t3.invalid:80"}
	r := seedRunnerWithSeededRow(t, pool, trackers)
	r.scraper.scrape = func(_ context.Context, trackerURL string, chunk []infohash.T) ([]scrapeItem, error) {
		if trackerURL == "udp://t3.invalid:80" {
			return nil, errors.New("one tracker down")
		}
		items := make([]scrapeItem, len(chunk))
		for i, ih := range chunk {
			switch string(ih[:]) {
			case string(hPos):
				items[i] = scrapeItem{Seeders: 31, Leechers: 4, Completed: 80}
			case string(hZero):
				items[i] = scrapeItem{Seeders: 0, Leechers: 0, Completed: 5}
			default:
				items[i] = scrapeItem{} // unknown to both healthy trackers
			}
		}
		return items, nil
	}

	st, err := r.RunBatch(ctx, true)
	require.NoError(t, err)
	require.Equal(t, 2, st.RespondedTrackers)
	require.Equal(t, 2, st.SourcesUpserted)
	require.Equal(t, 1, st.SourcesCleared, "healthy quorum (>=2 of 3) clears unknown tracker sources")

	var posSeeders, zeroSeeders int
	var unkContentSeeders *int
	var unkSourceCount int
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrent_contents where info_hash=$1`, hPos).Scan(&posSeeders))
	require.Equal(t, 31, posSeeders)
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrent_contents where info_hash=$1`, hZero).Scan(&zeroSeeders))
	require.Equal(t, 0, zeroSeeders)
	require.NoError(t, pool.QueryRow(ctx, `select count(*) from torrents_torrent_sources where source='tracker' and info_hash=$1`, hUnk).Scan(&unkSourceCount))
	require.Zero(t, unkSourceCount)
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrent_contents where info_hash=$1`, hUnk).Scan(&unkContentSeeders))
	require.Nil(t, unkContentSeeders)
}

// While the tracker that gave a count is silent, the others may raise the count
// but not lower or clear it. The torrent is not asked about again right away.
func TestPostgresSilentTrackerKeepsItsCounts(t *testing.T) {
	ctx := context.Background()
	pool := seedsTestPool(t)
	const quiet, other = "udp://t1.invalid:80", "udp://t2.invalid:80"
	unknown, dead := scrapeItem{}, scrapeItem{Completed: 9}
	answers := map[string]scrapeItem{}
	want := map[string]*int32{}
	for i, tc := range []struct {
		best, age string
		answer    scrapeItem
		count     int32 // -1: cleared
	}{
		{quiet, "2 days", unknown, 50},
		{quiet, "2 days", dead, 50},
		{quiet, "2 days", scrapeItem{Seeders: 3}, 50},
		{quiet, "2 days", scrapeItem{Seeders: 80}, 80},
		{quiet, "8 days", unknown, -1},
		{other, "2 days", unknown, -1},
		{other, "2 days", dead, 0},
		{other, "2 days", scrapeItem{Seeders: 3}, 3},
	} {
		h := insertStaleSeededTorrent(t, pool, uint32(i+1), 50)
		_, err := pool.Exec(ctx, `update torrent_tracker_seeds set best_tracker=$2,last_positive_at=now()-$3::text::interval where info_hash=$1`, h, tc.best, tc.age)
		require.NoError(t, err)
		answers[string(h)], want[string(h)] = tc.answer, &tc.count
		if tc.count < 0 {
			want[string(h)] = nil
		}
	}
	r := seedRunnerWithSeededRow(t, pool, []string{quiet, other, "udp://t3.invalid:80"})
	r.liveness = liveness.NewStore(r.store.pool)
	r.scraper.scrape = func(_ context.Context, trackerURL string, chunk []infohash.T) ([]scrapeItem, error) {
		if trackerURL == quiet {
			return nil, errors.New("no answer")
		}
		items := make([]scrapeItem, len(chunk))
		for i, h := range chunk {
			items[i] = answers[string(h[:])]
		}
		return items, nil
	}
	st, err := r.RunBatch(ctx, true)
	require.NoError(t, err)
	require.Equal(t, 2, st.SourcesCleared)
	require.Equal(t, 3, st.SourcesUpserted)
	require.Equal(t, 1, st.LivenessSuspect, "a zero says nothing about a count that is kept")
	due, err := r.store.SelectStale(ctx, r.cfg.MinRescrapeAge, 16)
	require.NoError(t, err)
	require.Empty(t, due, "refresh-seeds runs until nothing is due")
	for h, n := range want {
		for _, table := range []string{"torrent_tracker_seeds", "torrent_contents"} {
			var got *int32
			require.NoError(t, pool.QueryRow(ctx, `select seeders from `+table+` where info_hash=$1`, []byte(h)).Scan(&got))
			require.Equal(t, n, got, "%s %x", table, h)
		}
	}
}

func TestPostgresPerHashQuorumPreservesFailedChunkUnknowns(t *testing.T) {
	ctx := context.Background()
	pool := seedsTestPool(t)
	hChunk0 := insertStaleSeededTorrent(t, pool, 1, 55)
	hChunk1 := insertStaleSeededTorrent(t, pool, 2, 66)
	hChunkFail := insertStaleSeededTorrent(t, pool, 3, 88)

	trackers := []string{"udp://t1.invalid:80", "udp://t2.invalid:80", "udp://t3.invalid:80"}
	r := seedRunnerWithSeededRow(t, pool, trackers)
	r.cfg.MaxHashesPerPacket = 1
	r.scraper.cfg.MaxHashesPerPacket = 1
	// t1 starts on chunk 0, t2 starts on chunk 1; both answer chunks 0 & 1
	// (2/3 per-hash quorum -> MUST clear), while ALL trackers fail chunk 2
	// (hChunkFail -> 0/3 per-hash quorum -> MUST preserve!).
	r.scraper.scrape = func(_ context.Context, trackerURL string, chunk []infohash.T) ([]scrapeItem, error) {
		if trackerURL == "udp://t3.invalid:80" {
			return nil, errors.New("t3 offline")
		}
		if len(chunk) == 1 && string(chunk[0][:]) == string(hChunkFail) {
			return nil, errors.New("chunk failed")
		}
		return make([]scrapeItem, len(chunk)), nil // valid all-zero (unknown) response
	}

	st, err := r.RunBatch(ctx, true)
	require.NoError(t, err)
	require.Equal(t, 2, st.RespondedTrackers, "batch saw 2 distinct responding trackers")
	require.Equal(t, 2, st.SourcesCleared, "only hashes whose chunks reached per-hash quorum should clear")

	for _, clearedHash := range [][]byte{hChunk0, hChunk1} {
		var srcCount int
		var contentSeeders *int
		require.NoError(t, pool.QueryRow(ctx, `select count(*) from torrents_torrent_sources where source='tracker' and info_hash=$1`, clearedHash).Scan(&srcCount))
		require.Zero(t, srcCount, "unknown hash with 2/3 per-hash responders must clear stale tracker source")
		require.NoError(t, pool.QueryRow(ctx, `select seeders from torrent_contents where info_hash=$1`, clearedHash).Scan(&contentSeeders))
		require.Nil(t, contentSeeders)
	}

	var failSourceSeeders, failContentSeeders, failLedgerSeeders int
	var failLedgerKnown bool
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrents_torrent_sources where source='tracker' and info_hash=$1`, hChunkFail).Scan(&failSourceSeeders))
	require.Equal(t, 88, failSourceSeeders, "unknown hash whose chunk failed must preserve existing tracker source")
	require.NoError(t, pool.QueryRow(ctx, `select seeders from torrent_contents where info_hash=$1`, hChunkFail).Scan(&failContentSeeders))
	require.Equal(t, 88, failContentSeeders, "unknown hash whose chunk failed must preserve denormalized seeders")
	require.NoError(t, pool.QueryRow(ctx, `select tracker_known, seeders from torrent_tracker_seeds where info_hash=$1`, hChunkFail).Scan(&failLedgerKnown, &failLedgerSeeders))
	require.True(t, failLedgerKnown)
	require.Equal(t, 88, failLedgerSeeders, "unknown hash whose chunk failed must preserve ledger row")
}

func TestPostgresSelectStaleFreshMovieTVPriorityLane(t *testing.T) {
	ctx := context.Background()
	pool := seedsTestPool(t)
	store := NewStore(lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }))

	makeHash := func(id uint32) []byte {
		h := make([]byte, 20)
		binary.BigEndian.PutUint32(h[16:], id)
		return h
	}
	// Seed 10 old (>72h) never-checked torrents with low hash IDs (1..10).
	for i := uint32(1); i <= 10; i++ {
		h := makeHash(i)
		_, err := pool.Exec(ctx, `insert into torrents(info_hash,name,private,created_at) values($1,'Old.Movie',false,now()-interval '72 hours')`, h)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `insert into torrent_contents(id,info_hash,content_type) values($1,$2,'movie')`, fmt.Sprintf("old-%d", i), h)
		require.NoError(t, err)
	}
	// Seed 3 fresh (<48h) public movie/TV torrents with high hash IDs (1001..1003),
	// plus 1 fresh music torrent (non-movie/TV) and 1 fresh private movie.
	freshOldest := makeHash(1001)
	freshMid := makeHash(1002)
	freshNewest := makeHash(1003)
	freshMusic := makeHash(1004)
	freshPrivate := makeHash(1005)
	for _, row := range []struct {
		h       []byte
		id      string
		kind    string
		private bool
		age     string
	}{
		{freshOldest, "f1", "movie", false, "10 hours"},
		{freshMid, "f2", "tv_show", false, "2 hours"},
		{freshNewest, "f3", "movie", false, "5 minutes"},
		{freshMusic, "f4", "music", false, "1 minute"},
		{freshPrivate, "f5", "movie", true, "30 seconds"},
	} {
		_, err := pool.Exec(ctx, `insert into torrents(info_hash,name,private,created_at) values($1,'Fresh.Release', $2, now()-$3::interval)`, row.h, row.private, row.age)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `insert into torrent_contents(id,info_hash,content_type) values($1,$2,$3)`, row.id, row.h, row.kind)
		require.NoError(t, err)
	}

	// Batch of 4 never-checked hashes: fresh fast-lane gets up to 50% (2 slots),
	// picking the 2 newest public movie/TV torrents (freshNewest, freshMid) ahead
	// of linear hash-order backlog (1, 2), and never picking private or non-movie/TV.
	selected, err := store.SelectStale(ctx, 24*time.Hour, 4)
	require.NoError(t, err)
	require.Len(t, selected, 4)
	require.Equal(t, freshNewest, selected[0], "newest <48h movie/TV must lead fresh lane")
	require.Equal(t, freshMid, selected[1], "second newest <48h movie/TV must follow")
	require.Equal(t, makeHash(1), selected[2], "remaining 50% serves linear backlog")
	require.Equal(t, makeHash(2), selected[3], "remaining 50% serves linear backlog")
	for _, h := range selected {
		require.NotEqual(t, freshPrivate, h, "private fresh torrent must be excluded")
		require.NotEqual(t, freshMusic, h, "non-movie/TV torrent must not enter fresh movie/TV lane ahead of linear order")
	}
}

func TestPostgresSearchDemandPreservesExcessAndRunnerComputesConfidence(t *testing.T) {
	ctx := context.Background()
	pool := seedsTestPool(t)
	r := seedRunnerWithSeededRow(t, pool, []string{"udp://t1.invalid:80", "udp://t2.invalid:80"})

	// Insert 5 stale seeded torrents and record all 5 as search demand.
	var demandHashes [][]byte
	demandSet := make(map[string]bool, 5)
	for i := uint32(101); i <= 105; i++ {
		h := insertStaleSeededTorrent(t, pool, i, 7)
		demandHashes = append(demandHashes, h)
		demandSet[string(h)] = true
	}
	// Also insert 5 older non-demand torrents so background lanes have competition.
	for i := uint32(1); i <= 5; i++ {
		insertStaleSeededTorrent(t, pool, i, 3)
	}

	r.RecordSearchDemand(demandHashes)

	// First queryDemandHashes with limit=2 must return 2 demand hashes and keep the
	// remaining 3 queued rather than draining them prematurely.
	seen1 := make(map[string]struct{})
	never1, recheck1, err := r.store.queryDemandHashes(ctx, pool, 24*time.Hour, 2, seen1)
	require.NoError(t, err)
	batch1 := append(never1, recheck1...)
	require.Len(t, batch1, 2)
	for _, h := range batch1 {
		require.True(t, demandSet[string(h)], "returned hash must come from search demand")
	}
	r.store.demandMu.Lock()
	remaining := len(r.store.demand)
	r.store.demandMu.Unlock()
	require.Equal(t, 3, remaining, "unselected demand hashes must remain queued for subsequent cycles")

	seen2 := make(map[string]struct{})
	never2, recheck2, err := r.store.queryDemandHashes(ctx, pool, 24*time.Hour, 5, seen2)
	require.NoError(t, err)
	batch2 := append(never2, recheck2...)
	require.Len(t, batch2, 3, "second cycle must drain the remaining 3 queued demand hashes")

	// RunBatch should populate MeanConfidence from fresh tracker quorum observations.
	r.scraper.scrape = func(_ context.Context, _ string, chunk []infohash.T) ([]scrapeItem, error) {
		items := make([]scrapeItem, len(chunk))
		for i := range items {
			items[i] = scrapeItem{Seeders: 12, Leechers: 3, Completed: 40}
		}
		return items, nil
	}
	st, err := r.RunBatch(ctx, true)
	require.NoError(t, err)
	require.Equal(t, 10, st.Selected)
	require.Equal(t, 10, st.Seeded)
	require.Greater(t, st.MeanConfidence, 0.9, "2-tracker authoritative quorum must report high MeanConfidence")
}
