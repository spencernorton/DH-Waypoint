package processors

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/worker"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// rbReport is one line of JSON, so that runs of two builds can be compared.
type rbReport struct {
	Label           string             `json:"label"`
	Pinned          bool               `json:"pinned_snapshot"`
	Churn           int                `json:"earlier_jobs"`
	Concurrency     int                `json:"concurrency"`
	Seconds         float64            `json:"seconds"`
	JobsPerSecond   float64            `json:"jobs_per_second"`
	StepsPerSecond  float64            `json:"steps_per_second"`
	FailedOrStale   int                `json:"failed_or_stale"`
	ExtraAttempts   int                `json:"extra_attempts"`
	FinishEvents    map[string]float64 `json:"finish_events"`
	Waiting         [2]int             `json:"waiting_start_end"` // outbox rows and open jobs
	Fresh           [2]int             `json:"fresh_arrived_reviewed"`
	FreshMS         [2]float64         `json:"fresh_to_review_ms"` // p50, p95, as all pairs below
	QueueWaitMS     [2]float64         `json:"queue_wait_ms"`
	SearchIdleMS    [2]float64         `json:"search_idle_ms"`
	SearchLoadedMS  [2]float64         `json:"search_loaded_ms"`
	Searches        [3]int             `json:"searches_planned_done_failed"`
	PoolWaitMS      float64            `json:"pool_wait_ms_mean"` // of searches and workers
	WorkerMS        map[string]rbTime  `json:"worker_transactions"`
	BuffersPerStep  float64            `json:"buffers_per_step,omitempty"`
	StatementMS     float64            `json:"statement_ms_per_step,omitempty"`
	StatementCounts []string           `json:"statements,omitempty"`
}

type rbTime struct {
	P50    float64 `json:"p50_ms"`
	P95    float64 `json:"p95_ms"`
	Busy   float64 `json:"busy"` // transactions of this kind under way on average
	PerSec float64 `json:"per_second"`
}

// TestReviewMixedLoadBenchmark measures reviews, a fixed set of searches at a
// fixed rate and new torrents together, on synthetic data. Searches and workers
// share one pool, as in the running process, and every torrent passes two
// review steps. RB_PIN=1 keeps one snapshot open, as a long catalogue read does:
// the database then keeps every dead row version. RB_CHURN jobs have passed
// through the queue under it before the measurement starts.
//
//	DH_WAYPOINT_REVIEW_BENCH=1 RB_PIN=1 go test ./internal/processors \
//	  -run TestReviewMixedLoadBenchmark -count=1 -v
//
// It reports numbers only; nothing fails for being slow.
func TestReviewMixedLoadBenchmark(t *testing.T) {
	if os.Getenv("DH_WAYPOINT_REVIEW_BENCH") != "1" {
		t.Skip("set DH_WAYPOINT_REVIEW_BENCH=1 to measure the review queue")
	}
	out := rbReport{Label: os.Getenv("RB_LABEL"), Pinned: rqEnv("RB_PIN", 0) == 1, Churn: rqEnv("RB_CHURN", 5000), Concurrency: rqEnv("RB_CONCURRENCY", 16)}
	window := time.Duration(rqEnv("RB_WINDOW_S", 15)) * time.Second
	searchRate := rqEnv("RB_SEARCHES_PER_SECOND", 20)

	_, seedPool, _ := fixture(t)
	// The production pool keeps pgx's statement cache, unlike the fixture's.
	trace := &rqTrace{open: map[*pgx.Conn]*rqTx{}, spans: map[string][]time.Duration{}}
	cfg := seedPool.Config().Copy()
	cfg.MaxConns = int32(rqEnv("RB_POOL", 32))
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(testContext, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	conf := NewDefaultConfig()
	conf.ScanBatch, conf.PollInterval, conf.Concurrency, conf.PluginsDir = 64, time.Second, out.Concurrency, ""
	conf.PreferMappedMedia = rqEnv("RB_PREFER_MAPPED", 1) == 1
	conf.PayloadVerifierToken = namepolicy.SecretToken(strings.Repeat("verifier", 8))
	store, err := NewStore(conf, lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }), "synthetic-core-v1")
	require.NoError(t, err)
	reviewers := []*rqReviewer{rbReviewer("synthetic-first"), rbReviewer("synthetic-second")}
	require.NoError(t, store.SetPublicationConfig(serving.Config{RequiredProcessor: reviewers[0].identity.ID, RequiredProcessorArtifactDigest: reviewers[0].identity.ArtifactDigest}))
	for i, m := range reviewers {
		server := httptest.NewServer(m)
		t.Cleanup(server.Close)
		_, err = store.Register(testContext, m.identity.ID, v1.RegistryWrite{Endpoint: server.URL, Mode: "apply", State: "active", Priority: 10 * (i + 1), Configuration: json.RawMessage(`{}`)})
		require.NoError(t, err)
	}
	rqSeed(t, seedPool, rqEnv("RB_CATALOGUE", 20000), rqEnv("RB_PENDING", 15000), rqEnv("RB_HISTORY", 4900))
	if out.Pinned {
		pin, err := seedPool.BeginTx(testContext, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		require.NoError(t, err)
		defer rollback(pin)
		_, err = pin.Exec(testContext, `SELECT count(*) FROM torrents`)
		require.NoError(t, err)
	}
	rbChurn(t, seedPool, out.Churn)

	out.SearchIdleMS, _, _, _ = rbSearches(testContext, pool, searchRate, 3*time.Second)
	registry, err := worker.NewRegistry(worker.RegistryParams{Workers: []worker.Worker{store.Worker()}, Logger: zap.NewNop().Sugar()})
	require.NoError(t, err)
	registry.Registry.EnableAll()
	require.NoError(t, registry.Registry.Start(testContext))
	stop := sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(testContext, 15*time.Second)
		defer cancel()
		require.NoError(t, registry.Registry.Stop(ctx))
	})
	defer stop()
	time.Sleep(time.Duration(rqEnv("RB_WARM_S", 3)) * time.Second)

	waiting := func() (n int) {
		require.NoError(t, seedPool.QueryRow(testContext, `SELECT (SELECT count(*) FROM processor_publication_pending)+(SELECT count(*) FROM processor_jobs WHERE state IN('queued','deferred','leased'))`).Scan(&n))
		return n
	}
	trace.reset()
	out.Waiting[0] = waiting()
	// Statement counts are optional: the extension has to be preloaded.
	_, err = seedPool.Exec(testContext, `SELECT public.pg_stat_statements_reset(0,(SELECT oid FROM pg_database WHERE datname=current_database()),0)`)
	counted := err == nil
	var from, to time.Time
	require.NoError(t, seedPool.QueryRow(testContext, `SELECT clock_timestamp()`).Scan(&from))
	ctx, cancel := context.WithTimeout(testContext, window)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { rqFresh(ctx, seedPool, rqEnv("RB_FRESH_PER_SECOND", 4)) })
	waited := pool.Stat()
	var planned, done, failed int
	out.SearchLoadedMS, planned, done, failed = rbSearches(ctx, pool, searchRate, window)
	out.Searches = [3]int{planned, done, failed}
	if n := pool.Stat().AcquireCount() - waited.AcquireCount(); n > 0 {
		out.PoolWaitMS = float64((pool.Stat().AcquireDuration() - waited.AcquireDuration()).Microseconds()) / 1000 / float64(n)
	}
	wg.Wait()
	spans := trace.take()
	require.NoError(t, seedPool.QueryRow(testContext, `SELECT clock_timestamp()`).Scan(&to))
	out.Seconds = to.Sub(from).Seconds()
	var steps int
	require.NoError(t, seedPool.QueryRow(testContext, `SELECT count(*) FROM processor_attempts WHERE finished_at BETWEEN $1 AND $2`, from, to).Scan(&steps))
	if counted {
		out.BuffersPerStep, out.StatementMS, out.StatementCounts = rbStatements(t, seedPool, steps)
	}
	out.Waiting[1] = waiting()
	out.FinishEvents = map[string]float64{}
	for _, event := range []string{"retried", "pending", "recovered", "confirmed", "unsaved", "exhausted"} {
		if n := frEvents(store, event); n > 0 {
			out.FinishEvents[event] = n
		}
	}
	stop()

	var jobs int
	require.NoError(t, seedPool.QueryRow(testContext, `SELECT count(*) FILTER(WHERE state='completed'),count(*) FILTER(WHERE state IN('failed','stale')),
 COALESCE(sum(attempts-2) FILTER(WHERE state='completed'),0) FROM processor_jobs WHERE input<>'{}' AND finished_at BETWEEN $1 AND $2`, from, to).Scan(&jobs, &out.FailedOrStale, &out.ExtraAttempts))
	out.JobsPerSecond, out.StepsPerSecond = float64(jobs)/out.Seconds, float64(steps)/out.Seconds
	out.QueueWaitMS = rbQuantiles(t, seedPool, `SELECT queue_wait_ms::float8 FROM processor_attempts WHERE finished_at BETWEEN $1 AND $2`, from, to)
	out.FreshMS = rbQuantiles(t, seedPool, `SELECT 1000*extract(epoch FROM r.evaluated_at-t.created_at)::float8 FROM torrents t JOIN processor_publication_reviews r USING(info_hash) WHERE r.processor_id='synthetic-first' AND t.name LIKE 'Synthetic.Fresh.%' AND t.created_at BETWEEN $1 AND $2`, from, to)
	require.NoError(t, seedPool.QueryRow(testContext, `SELECT count(*),count(r.info_hash) FROM torrents t LEFT JOIN processor_publication_reviews r ON r.info_hash=t.info_hash AND r.processor_id='synthetic-first' WHERE t.name LIKE 'Synthetic.Fresh.%'`).Scan(&out.Fresh[0], &out.Fresh[1]))
	out.WorkerMS = map[string]rbTime{}
	for _, kind := range []string{"scan", "scan lock held", "claim", "prepare", "start", "finish"} {
		var total time.Duration
		for _, d := range spans[kind] {
			total += d
		}
		q := rbPair(spans[kind])
		out.WorkerMS[kind] = rbTime{P50: q[0], P95: q[1], Busy: total.Seconds() / out.Seconds, PerSec: float64(len(spans[kind])) / out.Seconds}
	}
	if kind := os.Getenv("RB_TRACE"); kind != "" {
		// The statements of one kind of worker transaction, as the worker sees them.
		maps.DeleteFunc(spans, func(name string, _ []time.Duration) bool { return !strings.HasPrefix(name, "statement "+kind+":") })
		fmt.Println(strings.Join(rqStatements(spans, out.Seconds), "\n"))
	}
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	fmt.Println("REVIEW_BENCH " + string(raw))
}

func rbReviewer(id string) *rqReviewer {
	return &rqReviewer{
		base: time.Duration(rqEnv("RB_BASE_MS", 3)) * time.Millisecond, item: time.Duration(rqEnv("RB_ITEM_MS", 1)) * time.Millisecond,
		slots: make(chan struct{}, 32), batch: true,
		identity: v1.Identity{ID: id, Version: "1.0.0", ModelVersion: "none", PolicyVersion: "test-v1", ArtifactDigest: strings.Repeat("a", 64)},
	}
}

// rbChurn passes jobs through the queue as the workers do: queued, leased and
// queued again for each of the two steps, then completed.
func rbChurn(t *testing.T, p *pgxpool.Pool, jobs int) {
	t.Helper()
	const page = 500
	for lo := 1; lo <= jobs; lo += page {
		ids := make([]string, 0, page)
		rows, err := p.Query(testContext, `INSERT INTO processor_jobs(job_id,info_hash,input_revision,pipeline_revision,epoch,input,source,plan,created_at,available_at)
 SELECT encode(sha256(int8send(-i)),'hex'),substring(sha256(int8send(-i)) from 1 for 20),repeat('a',64),repeat('b',64),epoch,'{}','{}','{}',now()-interval '1 day'+i*interval '1 ms',now()-interval '1 day'+i*interval '1 ms'
 FROM processor_control CROSS JOIN generate_series($1::int,$2::int) i WHERE singleton RETURNING job_id`, lo, min(jobs, lo+page-1))
		require.NoError(t, err)
		ids, err = pgx.AppendRows(ids, rows, pgx.RowTo[string])
		require.NoError(t, err)
		for _, set := range []string{
			`state='leased',lease_until=clock_timestamp()+interval '15 seconds'`, `state='queued',lease_until=NULL,available_at=clock_timestamp()`,
			`state='leased',lease_until=clock_timestamp()+interval '15 seconds'`, `state='completed',lease_until=NULL,available_at=clock_timestamp(),finished_at=clock_timestamp()`,
		} {
			_, err = p.Exec(testContext, `UPDATE processor_jobs SET `+set+` WHERE job_id=ANY($1)`, ids)
			require.NoError(t, err)
		}
	}
}

// rbSearches starts the same searches in the same order at a fixed rate,
// whether or not earlier ones have ended, and times each with its wait for a
// connection. A slower build therefore gets the same load.
func rbSearches(ctx context.Context, p *pgxpool.Pool, perSecond int, d time.Duration) (ms [2]float64, planned, done, failed int) {
	if perSecond < 1 {
		return
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var times []time.Duration
	tick := time.NewTicker(time.Second / time.Duration(perSecond))
	defer tick.Stop()
	for planned = 0; planned < int(d.Seconds()*float64(perSecond)); planned++ {
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
		if ctx.Err() != nil {
			break
		}
		term := fmt.Sprintf("harbor %d", planned*37%200)
		wg.Go(func() {
			start := time.Now()
			rows, err := p.Query(testContext, `SELECT c.info_hash FROM torrent_contents c JOIN torrents t USING(info_hash)
 WHERE c.content_type='movie' AND c.tsv @@ plainto_tsquery('simple',$1)
 AND NOT EXISTS(SELECT 1 FROM processor_publication_holds h WHERE h.info_hash=c.info_hash AND h.held)
 ORDER BY (EXISTS(SELECT 1 FROM processor_publication_reviews r WHERE r.info_hash=c.info_hash AND r.approved)) DESC,c.published_at DESC,c.info_hash LIMIT 100`, term)
			if err == nil {
				_, err = pgx.CollectRows(rows, pgx.RowTo[[]byte])
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed++
				return
			}
			times = append(times, time.Since(start))
		})
	}
	wg.Wait()
	return rbPair(times), planned, len(times), failed
}

func rbPair(d []time.Duration) [2]float64 {
	if len(d) == 0 {
		return [2]float64{}
	}
	slices.Sort(d)
	at := func(q float64) float64 { return float64(d[int(q*float64(len(d)-1))].Microseconds()) / 1000 }
	return [2]float64{at(.5), at(.95)}
}

func rbQuantiles(t *testing.T, p *pgxpool.Pool, sql string, args ...any) (out [2]float64) {
	t.Helper()
	require.NoError(t, p.QueryRow(testContext, `SELECT COALESCE(percentile_cont(.5) WITHIN GROUP(ORDER BY x),0),COALESCE(percentile_cont(.95) WITHIN GROUP(ORDER BY x),0) FROM (`+sql+`) q(x)`, args...).Scan(&out[0], &out[1]))
	return out
}

func rbStatements(t *testing.T, p *pgxpool.Pool, steps int) (buffers, ms float64, top []string) {
	t.Helper()
	rows, err := p.Query(testContext, `SELECT query,calls::float8,total_exec_time,(shared_blks_hit+shared_blks_read)::float8 FROM public.pg_stat_statements
 WHERE toplevel AND dbid=(SELECT oid FROM pg_database WHERE datname=current_database()) AND query LIKE '%processor\_%'
 AND query NOT LIKE '%FROM torrent_contents c JOIN torrents t USING(info_hash)%'
 ORDER BY total_exec_time DESC`)
	require.NoError(t, err)
	n := float64(max(1, steps))
	var query string
	var calls, total, blocks float64
	_, err = pgx.ForEachRow(rows, []any{&query, &calls, &total, &blocks}, func() error {
		buffers, ms = buffers+blocks/n, ms+total/n
		if len(top) < 12 {
			top = append(top, fmt.Sprintf("%.2f ms and %.0f buffers per call, %.2f calls per step: %.90s", total/calls, blocks/calls, calls/n, strings.Join(strings.Fields(query), " ")))
		}
		return nil
	})
	require.NoError(t, err)
	return buffers, ms, top
}
