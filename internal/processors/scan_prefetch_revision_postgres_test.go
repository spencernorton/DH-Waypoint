package processors

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/stretchr/testify/require"
)

const spSlateName = "Synthetic.Slate.2024.1080p.WEB-DL.H264-GROUP.mkv"

// spUnrevisioned leaves h as a torrent from before revisions existed: it has
// no revision row, but it waits in the outbox.
func spUnrevisioned(t *testing.T, p *pgxpool.Pool, h []byte) {
	t.Helper()
	_, err := p.Exec(testContext, `DELETE FROM processor_publication_sources WHERE info_hash=$1`, h)
	require.NoError(t, err)
}

// spCurrent is what currentSources keeps of reads.
func spCurrent(t *testing.T, p *pgxpool.Pool, reads map[string]sourceRead, hashes ...[]byte) map[string]sourceRead {
	t.Helper()
	tx, err := p.Begin(testContext)
	require.NoError(t, err)
	defer rollback(tx)
	out, err := currentSources(testContext, tx, reads, hashes)
	require.NoError(t, err)
	return out
}

// spItems returns the numbers of the torrents that were read, in order.
func spItems(reads map[string]sourceRead) []int {
	out := []int{}
	for h := range reads {
		out = append(out, int(h[0]))
	}
	slices.Sort(out)
	return out
}

// spStore is a store whose pool has max connections. busiest reports the most
// that were in use at once.
func spStore(t *testing.T, s *Store, p *pgxpool.Pool, max int32, concurrency int) (out *Store, pool *pgxpool.Pool, busiest func() int64) {
	t.Helper()
	var most atomic.Int64
	cfg := p.Config()
	cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = max, 0, 0
	cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
		for n := int64(pool.Stat().AcquiredConns()); ; {
			if old := most.Load(); n <= old || most.CompareAndSwap(old, n) {
				return true, nil
			}
		}
	}
	pool, err := pgxpool.NewWithConfig(testContext, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	conf := s.cfg
	conf.Concurrency, conf.MaxAttempts, conf.PollInterval, conf.PluginsDir = concurrency, 3, 100*time.Millisecond, ""
	out, err = NewStore(conf, lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }), s.policy)
	require.NoError(t, err)
	out.scanHold = time.Hour
	return out, pool, most.Load
}

// The first change of a torrent without a revision row gives it revision 1,
// which is also what a read before that change reports.
func TestPostgresScanPrefetchFirstRevisionIsAChange(t *testing.T) {
	s, p, _ := reviewerFixture(t)
	hashes := map[byte][]byte{}
	for n := byte(1); n <= 5; n++ {
		hashes[n] = seedTorrent(t, p, n, "movie")
	}
	for n := byte(1); n <= 4; n++ {
		spUnrevisioned(t, p, hashes[n])
	}
	// The scan has read ahead and waits for the control row during the changes.
	hold, err := p.Begin(testContext)
	require.NoError(t, err)
	defer rollback(hold)
	_, err = hold.Exec(testContext, `SELECT scan_after FROM processor_control WHERE singleton FOR NO KEY UPDATE`)
	require.NoError(t, err)
	s.readAhead = true
	type scanned struct {
		n   int
		err error
	}
	done := make(chan scanned, 1)
	go func() { n, err := s.Scan(testContext); done <- scanned{n, err} }()
	sbWait(t, p, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE 'SELECT scan_after FROM processor_control%')`)
	_, err = p.Exec(testContext, `UPDATE torrents SET name=$2 WHERE info_hash=$1`, hashes[1], spSlateName)
	require.NoError(t, err)
	// The name keeps its words; only a tag is new.
	_, err = p.Exec(testContext, `INSERT INTO torrent_tags(info_hash,name,created_at,updated_at) VALUES($1,'synthetic-late-tag',now(),now())`, hashes[2])
	require.NoError(t, err)
	_, err = p.Exec(testContext, `DELETE FROM torrents WHERE info_hash=$1`, hashes[3])
	require.NoError(t, err)
	for n := byte(1); n <= 2; n++ {
		require.EqualValues(t, 1, sbRevision(t, p, hashes[n]), "the first change starts at revision 1")
	}
	require.NoError(t, hold.Rollback(testContext))
	got := <-done
	require.NoError(t, got.err)
	require.Equal(t, 4, got.n, "all but the deleted torrent")

	job := func(n byte) (src source) {
		t.Helper()
		var raw []byte
		require.NoError(t, p.QueryRow(testContext, `SELECT source,publication_revision FROM processor_jobs WHERE info_hash=$1`, hashes[n]).Scan(&raw, &src.PublicationRevision))
		require.NoError(t, json.Unmarshal(raw, &src))
		return src
	}
	require.Equal(t, spSlateName, job(1).Name)
	require.EqualValues(t, 1, job(1).PublicationRevision)
	require.Equal(t, []string{"synthetic-late-tag"}, job(2).Tags)
	require.EqualValues(t, 1, job(4).PublicationRevision, "an unchanged one is read under the lock")
	for range got.n {
		ok, err := s.RunOne(testContext)
		require.NoError(t, err, "no queued source is stale")
		require.True(t, ok)
	}
}

func TestPostgresScanPrefetchKeepsOnlyExistingRevisions(t *testing.T) {
	s, p, _ := reviewerFixture(t)
	hashes := map[byte][]byte{}
	for n := byte(1); n <= 6; n++ {
		hashes[n] = seedTorrent(t, p, n, "movie")
	}
	// The lowest valid revision is still read ahead.
	_, err := p.Exec(testContext, `UPDATE processor_publication_sources SET revision=1`)
	require.NoError(t, err)
	reads := s.prefetchSources(testContext, nil)
	require.Equal(t, []int{1, 2, 3, 4, 5, 6}, spItems(reads))
	all := [][]byte{hashes[1], hashes[2], hashes[3], hashes[4], hashes[5], hashes[6]}
	require.Equal(t, reads, spCurrent(t, p, reads, all...), "nothing changed")

	for n, sql := range map[byte]string{
		2: `UPDATE torrents SET size=size+1 WHERE info_hash=$1`,
		3: `DELETE FROM torrents WHERE info_hash=$1`,
		4: `DELETE FROM processor_publication_sources WHERE info_hash=$1`,
		5: `UPDATE processor_publication_sources SET revision=0 WHERE info_hash=$1`,
	} {
		_, err = p.Exec(testContext, sql, hashes[n])
		require.NoError(t, err, n)
	}
	// A read with an empty stamp must not match a missing or a zero row.
	for _, n := range []byte{4, 5} {
		read := reads[string(hashes[n])]
		read.stamp = sourceStamp{}
		reads[string(hashes[n])] = read
	}
	require.Equal(t, []int{1, 6}, spItems(spCurrent(t, p, reads, all...)))
	require.Equal(t, []int{1, 2, 6}, spItems(s.prefetchSources(testContext, nil)), "a source without a revision is not read ahead")
}

func TestPostgresScanPrefetchSharesTheWorkersSlots(t *testing.T) {
	s, p, _ := reviewerFixture(t)
	const torrents = 30
	for n := byte(1); n <= torrents; n++ {
		seedTorrent(t, p, n, "movie")
	}
	t.Run("one slot", func(t *testing.T) {
		small, pool, _ := spStore(t, s, p, 2, 8)
		require.Equal(t, 1, cap(small.slots()))
		// An ordinary request has the other connection all the time.
		request, err := pool.Acquire(testContext)
		require.NoError(t, err)
		defer request.Release()
		require.Len(t, spItems(small.prefetchSources(testContext, nil)), torrents)
		require.Empty(t, small.slots())
	})
	t.Run("no more readers than slots", func(t *testing.T) {
		small, _, busiest := spStore(t, s, p, 8, 2)
		require.Len(t, spItems(small.prefetchSources(testContext, nil)), torrents)
		require.LessOrEqual(t, busiest(), int64(2))
		require.Empty(t, small.slots())
	})
	t.Run("a worker keeps a slot", func(t *testing.T) {
		small, _, busiest := spStore(t, s, p, 8, 2)
		release, err := small.reserve(testContext)
		require.NoError(t, err)
		defer release()
		start := time.Now()
		require.Len(t, spItems(small.prefetchSources(testContext, nil)), torrents)
		require.Less(t, time.Since(start), prefetchTimeout, "readers without work do not wait for a slot")
		require.EqualValues(t, 1, busiest())
	})
	t.Run("workers have every slot", func(t *testing.T) {
		small, _, busiest := spStore(t, s, p, 4, 8)
		for range cap(small.slots()) {
			release, err := small.reserve(testContext)
			require.NoError(t, err)
			defer release()
		}
		start := time.Now()
		require.Empty(t, spItems(small.prefetchSources(testContext, nil)))
		require.Less(t, time.Since(start), 3*prefetchTimeout)
		require.Zero(t, busiest(), "it waits without a connection")
	})
}

// Whatever the pool does, reading ahead ends, gives its slots back and leaves
// the rest to the scan.
func TestPostgresScanPrefetchSurvivesEmptyAndSlowPools(t *testing.T) {
	s, p, _ := reviewerFixture(t)
	const torrents = 12
	for n := byte(1); n <= torrents; n++ {
		seedTorrent(t, p, n, "movie")
	}
	bounded := func(t *testing.T, small *Store) {
		t.Helper()
		start := time.Now()
		require.Empty(t, spItems(small.prefetchSources(testContext, nil)))
		require.Less(t, time.Since(start), 3*prefetchTimeout)
		require.Empty(t, small.slots())
	}
	t.Run("unavailable", func(t *testing.T) {
		none, err := NewStore(s.cfg, lazy.New(func() (*pgxpool.Pool, error) { return nil, errors.New("synthetic_unavailable") }), s.policy)
		require.NoError(t, err)
		bounded(t, none)
	})
	t.Run("slow", func(t *testing.T) {
		small, _, _ := spStore(t, s, p, 4, 8)
		// Every source read waits for this lock; choosing the torrents does not.
		hold, err := p.Begin(testContext)
		require.NoError(t, err)
		defer rollback(hold)
		_, err = hold.Exec(testContext, `LOCK TABLE torrent_tags IN ACCESS EXCLUSIVE MODE`)
		require.NoError(t, err)
		bounded(t, small)
	})
	t.Run("empty", func(t *testing.T) {
		small, pool, _ := spStore(t, s, p, 2, 8)
		var held []*pgxpool.Conn
		for range 2 {
			c, err := pool.Acquire(testContext)
			require.NoError(t, err)
			held = append(held, c)
		}
		bounded(t, small)
		for _, c := range held {
			c.Release()
		}
		small.readAhead = true
		n, err := small.Scan(testContext)
		require.NoError(t, err)
		require.Equal(t, torrents, n)
	})
}

// Scans that read ahead and more workers than connections finish all work.
func TestPostgresScanPrefetchAndWorkersShareASmallPool(t *testing.T) {
	s, p, _ := reviewerFixture(t)
	const torrents = 80
	for n := byte(1); n <= torrents; n++ {
		h := seedTorrent(t, p, n, "movie")
		if n%4 == 0 {
			spUnrevisioned(t, p, h)
		}
	}
	small, _, _ := spStore(t, s, p, 2, 16)
	small.cfg.ScanBatch = 16
	small.readAhead = true
	rsRun(t, small, func() bool {
		var n int
		require.NoError(t, p.QueryRow(testContext, `SELECT count(*) FROM processor_jobs WHERE state='completed'`).Scan(&n))
		return n == torrents
	})
	require.Empty(t, small.slots())
}
