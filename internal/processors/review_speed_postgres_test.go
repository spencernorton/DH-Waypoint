package processors

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/worker"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// rsStore is a second worker process on the fixture's database.
func rsStore(t *testing.T, s *Store, concurrency int) *Store {
	t.Helper()
	cfg := s.cfg
	cfg.Concurrency, cfg.MaxAttempts, cfg.PollInterval, cfg.PluginsDir = concurrency, 3, 100*time.Millisecond, ""
	out, err := NewStore(cfg, s.pool, s.policy)
	require.NoError(t, err)
	out.scanHold = time.Hour
	return out
}

func rsRun(t *testing.T, s *Store, done func() bool) {
	t.Helper()
	r, err := worker.NewRegistry(worker.RegistryParams{Workers: []worker.Worker{s.Worker()}, Logger: zap.NewNop().Sugar()})
	require.NoError(t, err)
	r.Registry.EnableAll()
	require.NoError(t, r.Registry.Start(testContext))
	defer func() { require.NoError(t, r.Registry.Stop(testContext)) }()
	require.Eventually(t, done, 60*time.Second, 20*time.Millisecond)
}

// The same torrents and answers give the same stored outcome whether the
// service takes jobs one by one or in batches.
func TestPostgresBatchedReviewsStoreTheSameOutcome(t *testing.T) {
	type stored struct {
		State, Outcome, Kind string
		Approved             *bool
		Reason               *string
		Attempts             int
		Tags                 string
	}
	outcomes := func(batch bool) (map[string]stored, int64) {
		s, p, _ := fixture(t)
		const torrents = 60
		for n := byte(1); n <= torrents; n++ {
			seedTorrent(t, p, n, []any{"movie", nil}[n%2])
		}
		var deferred sync.Map
		var batches atomic.Int64
		answer := func(j v1.Job) v1.Result {
			switch n := mustDecodeHash(j.Input.InfoHash)[0]; {
			case n%7 == 0:
				return v1.Result{Binding: j.Binding, Outcome: v1.Abstained}
			case n%5 == 0:
				if _, again := deferred.LoadOrStore(n, true); !again {
					return v1.Result{Binding: j.Binding, Outcome: v1.Deferred}
				}
			case n%11 == 0:
				r := result(j, "movie")
				r.JobID = strings.Repeat("0", 64) // never valid; the step fails
				return r
			}
			r := result(j, "movie")
			r.Proposal.AddTags = []string{"synthetic-reviewed"}
			return r
		}
		svc := newService(t, "synthetic-reviewer", []v1.Stage{v1.Classify}, answer)
		inner := svc.server.Config.Handler
		svc.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !batch || r.URL.Path != "/v1/process_batch" {
				if r.URL.Path == "/v1/process" {
					time.Sleep(5 * time.Millisecond)
				}
				inner.ServeHTTP(w, r)
				return
			}
			batches.Add(1)
			var req v1.BatchRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			out := v1.BatchResponse{Contract: v1.Contract, Processor: svc.identity}
			for _, j := range req.Jobs {
				raw, _ := json.Marshal(answer(j))
				out.Results = append(out.Results, v1.BatchItemResult{Status: http.StatusOK, Body: raw})
			}
			time.Sleep(5 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		})
		register(t, s, svc)
		rsRun(t, rsStore(t, s, 16), func() bool {
			var n int
			require.NoError(t, p.QueryRow(testContext, `SELECT count(*) FROM processor_jobs WHERE state='completed'`).Scan(&n))
			return n == torrents
		})
		rows, err := p.Query(testContext, `SELECT encode(j.info_hash,'hex'),j.state,j.outcome,COALESCE(c.content_type,''),r.approved,r.reason,j.attempts,
 COALESCE((SELECT string_agg(name,',' ORDER BY name) FROM torrent_tags t WHERE t.info_hash=j.info_hash),'')
 FROM processor_jobs j JOIN torrent_contents c USING(info_hash) JOIN processor_applications a USING(info_hash) LEFT JOIN processor_publication_reviews r USING(info_hash)`)
		require.NoError(t, err)
		out := map[string]stored{}
		for rows.Next() {
			var h string
			var x stored
			require.NoError(t, rows.Scan(&h, &x.State, &x.Outcome, &x.Kind, &x.Approved, &x.Reason, &x.Attempts, &x.Tags))
			out[h] = x
		}
		require.NoError(t, rows.Err())
		require.Len(t, out, torrents)
		var open int
		require.NoError(t, p.QueryRow(testContext, `SELECT count(*) FROM processor_attempts WHERE finished_at IS NULL`).Scan(&open))
		require.Zero(t, open)
		return out, batches.Load()
	}
	single, none := outcomes(false)
	batched, batches := outcomes(true)
	require.Zero(t, none)
	require.Positive(t, batches)
	require.Equal(t, single, batched)
}

// Concurrent claims share transactions, but every lease reaches exactly one
// caller, in order, within the capacity, and none is left without a holder.
func TestPostgresSharedClaimsLoseNoLease(t *testing.T) {
	s, pool, _ := fixture(t)
	const jobs, capacity = 200, 24
	_, err := pool.Exec(testContext, `INSERT INTO processor_jobs
 (job_id,info_hash,input_revision,pipeline_revision,epoch,input,source,plan,created_at,available_at)
 SELECT lpad(i::text,64,'0'),decode(lpad(i::text,40,'0'),'hex'),repeat('a',64),repeat('b',64),epoch,'{}','{}','{}',
 now()-interval '1 hour'+i*interval '1 second',now()-interval '1 hour'+i*interval '1 second'
 FROM processor_control CROSS JOIN generate_series(1,$1::int) i WHERE singleton`, jobs)
	require.NoError(t, err)
	stores := []*Store{rsStore(t, s, capacity), rsStore(t, s, capacity)}
	seen := map[string]bool{}
	for round := 0; len(seen) < jobs; round++ {
		require.Less(t, round, 60)
		var mu sync.Mutex
		var got []*Lease
		var wg sync.WaitGroup
		for i := range 40 {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(testContext, 10*time.Second)
				if i%4 == 0 {
					// Some callers give up at an arbitrary moment.
					cancel()
					ctx, cancel = context.WithTimeout(testContext, time.Duration(1+i)*time.Millisecond)
				}
				defer cancel()
				if l, _ := stores[i%2].Claim(ctx); l != nil {
					mu.Lock()
					got = append(got, l)
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		require.LessOrEqual(t, len(got), capacity)
		ids := make([]string, len(got))
		for i, l := range got {
			require.False(t, seen[l.ID], "leased twice")
			seen[l.ID], ids[i] = true, l.ID
			require.EqualValues(t, 1, l.Generation)
			require.False(t, l.deadline.IsZero())
		}
		var leased, held int
		require.NoError(t, pool.QueryRow(testContext, `SELECT count(*),count(*) FILTER(WHERE job_id=ANY($1)) FROM processor_jobs WHERE state='leased'`, ids).Scan(&leased, &held))
		require.Equal(t, len(got), held)
		require.Equal(t, held, leased, "a lease without a holder blocks capacity until it expires")
		var skipped int
		require.NoError(t, pool.QueryRow(testContext, `SELECT count(*) FROM processor_jobs WHERE state='queued' AND created_at<(SELECT max(created_at) FROM processor_jobs WHERE job_id=ANY($1))`, ids).Scan(&skipped))
		require.Zero(t, skipped, "the oldest jobs come first")
		_, err = pool.Exec(testContext, `UPDATE processor_jobs SET state='completed',lease_until=NULL,finished_at=now() WHERE state='leased'`)
		require.NoError(t, err)
	}
	for _, st := range stores {
		require.Empty(t, st.dispatch.waiting)
	}
}

// Sharing a claim keeps every other claim for the oldest job.
func TestPostgresSharedClaimsAlternateMappedTurns(t *testing.T) {
	s, pool, _ := fixture(t)
	s.cfg.Concurrency, s.cfg.PreferMappedMedia = 16, true
	seedDispatchJobs(t, pool) // jobs 4 to 12 are mapped
	leases, err := s.claim(testContext, 5)
	require.NoError(t, err)
	var ids []string
	for _, l := range leases {
		ids = append(ids, strings.TrimLeft(l.ID, "0"))
	}
	require.Equal(t, []string{"1", "4", "2", "5", "3"}, ids)
	next, err := s.Claim(testContext)
	require.NoError(t, err)
	require.Equal(t, "6", strings.TrimLeft(next.ID, "0"), "the next claim continues the turns")
}

func rsJobs(t *testing.T, p *pgxpool.Pool) []string {
	t.Helper()
	rows, err := p.Query(testContext, `SELECT concat_ws('|',job_id,encode(info_hash,'hex'),input_revision,pipeline_revision,publication_revision,input,source,plan) FROM processor_jobs ORDER BY job_id`)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return out
}

func TestPostgresReadingAheadQueuesTheSameJobs(t *testing.T) {
	s, p, _ := reviewerFixture(t)
	for n := byte(1); n <= 40; n++ {
		h := seedTorrent(t, p, n, []any{"movie", "tv_show", nil}[n%3])
		var sql string
		switch n % 5 {
		case 0:
			sql = `UPDATE torrents SET private=true WHERE info_hash=$1`
		case 1:
			sql = `UPDATE torrents SET created_at=now()-interval '3 days' WHERE info_hash=$1`
		case 2:
			sql = `DELETE FROM processor_publication_pending WHERE info_hash=$1`
		case 3:
			sql = `INSERT INTO torrent_tags(info_hash,name,created_at,updated_at) VALUES($1,'synthetic-tag',now(),now())`
		default:
			sql = `UPDATE torrents SET files_status='multi' WHERE info_hash=$1`
		}
		_, err := p.Exec(testContext, sql, h)
		require.NoError(t, err)
	}
	_, err := p.Exec(testContext, `CREATE TABLE rs_pending AS SELECT * FROM processor_publication_pending`)
	require.NoError(t, err)
	queue := func(ahead bool) ([]string, []string) {
		_, err := p.Exec(testContext, `DELETE FROM processor_jobs; DELETE FROM processor_publication_pending; INSERT INTO processor_publication_pending SELECT * FROM rs_pending;
 UPDATE processor_control SET scan_after=''`)
		require.NoError(t, err)
		other := rsStore(t, s, 1)
		require.NoError(t, other.SetPublicationConfig(s.publication))
		reads := other.prefetchSources(testContext, nil)
		for n := range 5 {
			other.readAhead = ahead
			_, err = other.Scan(testContext)
			require.NoError(t, err)
			if n > 0 {
				continue
			}
			rows, err := p.Query(testContext, `SELECT info_hash FROM processor_jobs`)
			require.NoError(t, err)
			queued, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
			require.NoError(t, err)
			require.NotEmpty(t, queued)
			for _, h := range queued {
				require.Contains(t, reads, string(h), "the scan's choice was read ahead")
			}
		}
		rows, err := p.Query(testContext, `SELECT encode(info_hash,'hex') FROM processor_publication_pending ORDER BY 1`)
		require.NoError(t, err)
		left, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return rsJobs(t, p), left
	}
	want, wantLeft := queue(false)
	got, gotLeft := queue(true)
	require.NotEmpty(t, want)
	require.Equal(t, want, got)
	require.Equal(t, wantLeft, gotLeft)
}

// What changes between the read and the lock is read again under the lock.
func TestPostgresScanDropsSourcesThatChangedSinceTheyWereRead(t *testing.T) {
	s, p, _ := reviewerFixture(t)
	changes := map[byte]string{
		1: `UPDATE torrents SET name='Synthetic.Renamed.2024.1080p.WEB-DL.mkv' WHERE info_hash=$1`,
		2: `UPDATE torrents SET private=true WHERE info_hash=$1`,
		3: `INSERT INTO torrent_tags(info_hash,name,created_at,updated_at) VALUES($1,'synthetic-late-tag',now(),now())`,
		// Neither has a trigger that raises the revision.
		4: `INSERT INTO processor_core_receipts(info_hash,source_digest,content_id,outcome,core_policy,processing_outcome) SELECT info_hash,sha256('synthetic'),id,'matched','synthetic-core-v1','completed' FROM torrent_contents WHERE info_hash=$1`,
		5: `INSERT INTO processor_reprocess_requests(request_id,request_digest,origin_job_id,info_hash,expected_pipeline_revision,reason,state,core_job_id,origin_export,before_snapshot)
 VALUES(repeat('e',64),'synthetic','synthetic',$1,'synthetic','synthetic_review','settled','synthetic','{}','{}')`,
		6: `INSERT INTO processor_publication_holds(info_hash,held,reason,request_id) VALUES($1,true,'synthetic_hold',repeat('f',64))`,
		7: `DELETE FROM torrents WHERE info_hash=$1`,
	}
	hashes := map[byte][]byte{}
	for n := byte(1); n <= 9; n++ {
		hashes[n] = seedTorrent(t, p, n, "movie")
	}
	// Another session holds the control row, so the scan has read its sources
	// and waits for the lock when they change.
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
	for n, sql := range changes {
		_, err = p.Exec(testContext, sql, hashes[n])
		require.NoError(t, err, n)
	}
	require.NoError(t, hold.Rollback(testContext))
	got := <-done
	require.NoError(t, got.err)
	require.Equal(t, 6, got.n, "all but the private, the held and the deleted torrent")
	// Every queued job has the source as it is now, so none is stale.
	for range got.n {
		ok, err := s.RunOne(testContext)
		require.NoError(t, err)
		require.True(t, ok)
	}
	var completed int
	require.NoError(t, p.QueryRow(testContext, `SELECT count(*) FROM processor_jobs WHERE state='completed'`).Scan(&completed))
	require.Equal(t, 6, completed)

	reads := s.prefetchSources(testContext, nil)
	require.NotContains(t, reads, string(hashes[7]))
}

// The workers together never use more than half of the pool for their longer
// transactions.
func TestPostgresWorkersLeaveConnectionsForSearches(t *testing.T) {
	s, p, _ := fixture(t)
	many := rsStore(t, s, 32)
	half := int(p.Config().MaxConns) / 2
	var releases []func()
	for range min(32, half) {
		release, err := many.reserve(testContext)
		require.NoError(t, err)
		releases = append(releases, release)
	}
	ctx, cancel := context.WithTimeout(testContext, 20*time.Millisecond)
	defer cancel()
	if half < 32 {
		_, err := many.reserve(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
	for _, release := range releases {
		release()
	}
	release, err := many.reserve(testContext)
	require.NoError(t, err)
	release()
}
