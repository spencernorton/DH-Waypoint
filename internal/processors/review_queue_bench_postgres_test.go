package processors

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

// TestReviewQueueBenchmark measures the running worker on synthetic data. It
// changes no expectation and reports numbers only, so it needs an explicit
// opt-in next to the disposable database:
//
//	DH_WAYPOINT_REVIEW_BENCH=1 go test ./internal/processors -run TestReviewQueueBenchmark -count=1 -v
//
// The reviewer is a model of a service, not a real one: RQ_BASE_MS is spent per
// request, RQ_ITEM_MS per job, and RQ_PARALLEL requests run at once. See rqEnv
// for all settings.
func TestReviewQueueBenchmark(t *testing.T) {
	if os.Getenv("DH_WAYPOINT_REVIEW_BENCH") != "1" {
		t.Skip("set DH_WAYPOINT_REVIEW_BENCH=1 to measure the review queue")
	}
	catalogue := rqEnv("RQ_CATALOGUE", 20000)    // stored torrents, all without a review
	pending := rqEnv("RQ_PENDING", 4000)         // of these, changes waiting for admission
	history := rqEnv("RQ_HISTORY", 9950)         // finished jobs kept from earlier work
	freshRate := rqEnv("RQ_FRESH_PER_SECOND", 4) // new torrents while it runs
	searchers := rqEnv("RQ_SEARCHERS", 2)        // concurrent readers
	concurrency := rqEnv("RQ_CONCURRENCY", 2)    // PROCESSORS_CONCURRENCY
	warm := time.Duration(rqEnv("RQ_WARM_S", 3)) * time.Second
	window := time.Duration(rqEnv("RQ_WINDOW_S", 20)) * time.Second

	_, seedPool, _ := fixture(t)
	model := &rqReviewer{
		base:     time.Duration(rqEnv("RQ_BASE_MS", 3)) * time.Millisecond,
		item:     time.Duration(rqEnv("RQ_ITEM_MS", 0)) * time.Millisecond,
		slots:    make(chan struct{}, rqEnv("RQ_PARALLEL", 32)),
		batch:    rqEnv("RQ_BATCH", 1) == 1,
		identity: v1.Identity{ID: "synthetic-reviewer", Version: "1.0.0", ModelVersion: "none", PolicyVersion: "test-v1", ArtifactDigest: strings.Repeat("a", 64)},
	}
	server := httptest.NewServer(model)
	t.Cleanup(server.Close)

	// The production pool keeps pgx's default statement cache; the fixture's
	// simple protocol would plan every statement again.
	trace := &rqTrace{open: map[*pgx.Conn]*rqTx{}, spans: map[string][]time.Duration{}}
	cfg := seedPool.Config().Copy()
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(testContext, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	conf := NewDefaultConfig()
	conf.ScanBatch, conf.PollInterval, conf.Concurrency, conf.PluginsDir = 64, time.Second, concurrency, ""
	conf.PreferMappedMedia = rqEnv("RQ_PREFER_MAPPED", 0) == 1
	conf.PayloadVerifierToken = namepolicy.SecretToken(strings.Repeat("verifier", 8))
	store, err := NewStore(conf, lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }), "synthetic-core-v1")
	require.NoError(t, err)
	require.Equal(t, 150*time.Millisecond, store.scanHold)
	publication := serving.Config{RequiredProcessor: model.identity.ID, RequiredProcessorArtifactDigest: model.identity.ArtifactDigest}
	if rqEnv("RQ_VERIFIER", 1) == 1 {
		publication.RequiredPayloadVerifierArtifactDigest = strings.Repeat("b", 64)
	}
	require.NoError(t, store.SetPublicationConfig(publication))
	_, err = store.Register(testContext, model.identity.ID, v1.RegistryWrite{Endpoint: server.URL, Mode: "apply", State: "active", Configuration: json.RawMessage(`{}`)})
	require.NoError(t, err)
	rqSeed(t, seedPool, catalogue, pending, history)
	if ms := rqEnv("RQ_SOURCE_MS", 0); ms > 0 {
		// Model a large catalogue on slow storage: every source read waits.
		_, err = seedPool.Exec(testContext, fmt.Sprintf(`ALTER FUNCTION torrent_files_for_hash(bytea) RENAME TO rq_stored_files;
CREATE FUNCTION torrent_files_for_hash(target_hash bytea) RETURNS TABLE(info_hash bytea,"index" integer,path text,size bigint,extension text,created_at timestamptz,updated_at timestamptz)
 LANGUAGE plpgsql AS $$BEGIN PERFORM pg_sleep(%g); RETURN QUERY SELECT * FROM rq_stored_files(target_hash); END$$`, float64(ms)/1000))
		require.NoError(t, err)
	}

	search := func(ctx context.Context) error {
		// The shape of a serving search: text match, type filter and an approved
		// review, newest first.
		rows, err := seedPool.Query(ctx, `SELECT c.info_hash FROM torrent_contents c JOIN torrents t USING(info_hash)
 WHERE c.content_type='movie' AND c.tsv @@ plainto_tsquery('simple',$1)
 AND NOT EXISTS(SELECT 1 FROM processor_publication_holds h WHERE h.info_hash=c.info_hash AND h.held)
 ORDER BY (EXISTS(SELECT 1 FROM processor_publication_reviews r WHERE r.info_hash=c.info_hash AND r.approved)) DESC,c.published_at DESC LIMIT 100`,
			pgx.QueryExecModeCacheDescribe, "harbor "+strconv.Itoa(rand.IntN(200)))
		if err != nil {
			return err
		}
		_, err = pgx.CollectRows(rows, pgx.RowTo[[]byte])
		return err
	}
	idle := rqSearch(testContext, search, searchers, 2*time.Second)

	registry, err := worker.NewRegistry(worker.RegistryParams{Workers: []worker.Worker{store.Worker()}, Logger: zap.NewNop().Sugar()})
	require.NoError(t, err)
	registry.Registry.EnableAll()
	require.NoError(t, registry.Registry.Start(testContext))
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			ctx, cancel := context.WithTimeout(testContext, 15*time.Second)
			defer cancel()
			require.NoError(t, registry.Registry.Stop(ctx))
		}
	}
	defer stop()
	time.Sleep(warm)
	trace.reset()
	model.reset()
	var from, to time.Time
	require.NoError(t, seedPool.QueryRow(testContext, `SELECT clock_timestamp()`).Scan(&from))
	before := rqCounters(t, seedPool)

	ctx, cancel := context.WithTimeout(testContext, window)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { rqFresh(ctx, seedPool, freshRate) })
	var active, blocked, samples float64
	var used int32
	wg.Go(func() {
		for ctx.Err() == nil {
			var a, b float64
			if seedPool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE state='active'),count(*) FILTER(WHERE wait_event_type='Lock')
 FROM pg_stat_activity WHERE datname=current_database() AND backend_type='client backend' AND pid<>pg_backend_pid()`).Scan(&a, &b) == nil {
				active, blocked, samples = active+a, blocked+b, samples+1
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	wg.Go(func() {
		for ctx.Err() == nil {
			used = max(used, pool.Stat().AcquiredConns())
			time.Sleep(time.Millisecond)
		}
	})
	loaded := rqSearch(ctx, search, searchers, window)
	wg.Wait()
	require.NoError(t, seedPool.QueryRow(testContext, `SELECT clock_timestamp()`).Scan(&to))
	after := rqCounters(t, seedPool)
	spans := trace.take()
	calls, jobs := model.calls.Load(), model.jobs.Load()

	var completed, failed, open int
	require.NoError(t, seedPool.QueryRow(testContext, `SELECT count(*) FILTER(WHERE state='completed' AND finished_at BETWEEN $1 AND $2),
 count(*) FILTER(WHERE state IN('failed','stale') AND finished_at BETWEEN $1 AND $2),count(*) FILTER(WHERE state IN('queued','deferred','leased')) FROM processor_jobs`, from, to).Scan(&completed, &failed, &open))
	seconds := to.Sub(from).Seconds()
	report := []string{
		fmt.Sprintf("throughput: %.1f reviews/s (%d in %.1fs, %d failed or stale, %d waiting at the end)", float64(completed)/seconds, completed, seconds, failed, open),
		"queue wait: " + rqRow(t, seedPool, `SELECT 1000*extract(epoch FROM a.started_at-j.created_at) FROM processor_jobs j JOIN processor_attempts a USING(job_id) WHERE j.state='completed' AND j.finished_at BETWEEN $1 AND $2`, from, to),
		"service round trip to apply: " + rqRow(t, seedPool, `SELECT 1000*extract(epoch FROM a.finished_at-a.started_at) FROM processor_jobs j JOIN processor_attempts a USING(job_id) WHERE j.state='completed' AND j.finished_at BETWEEN $1 AND $2`, from, to),
		"fresh torrent to review: " + rqRow(t, seedPool, `SELECT 1000*extract(epoch FROM r.evaluated_at-t.created_at) FROM torrents t JOIN processor_publication_reviews r USING(info_hash) WHERE t.name LIKE 'Synthetic.Fresh.%' AND t.created_at BETWEEN $1 AND $2`, from, to),
	}
	var arrived, reviewed int
	require.NoError(t, seedPool.QueryRow(testContext, `SELECT count(*),count(r.info_hash) FROM torrents t LEFT JOIN processor_publication_reviews r USING(info_hash) WHERE t.name LIKE 'Synthetic.Fresh.%'`).Scan(&arrived, &reviewed))
	report = append(report, fmt.Sprintf("fresh torrents: %d arrived, %d reviewed", arrived, reviewed))
	for _, k := range []string{"scan", "scan lock held", "claim", "prepare", "start", "finish", "prune", "other"} {
		report = append(report, fmt.Sprintf("tx %s: %s, %.1f/s", k, rqStats(spans[k]), float64(len(spans[k]))/seconds))
	}
	if rqEnv("RQ_STATEMENTS", 0) == 1 {
		report = append(report, rqStatements(spans, seconds)...)
	}
	report = append(report,
		fmt.Sprintf("service: %d requests, %.1f jobs per request, %d batches", calls, float64(jobs)/float64(max(1, calls)), model.batches.Load()),
		fmt.Sprintf("database: %.2f active sessions, %.2f waiting for a lock, at most %d of %d connections, %.0f commits/s, %.1f MB WAL/s", active/samples, blocked/samples, used, pool.Config().MaxConns, (after[0]-before[0])/seconds, (after[1]-before[1])/seconds/1e6),
		"search idle: "+rqStats(idle), "search under load: "+rqStats(loaded))
	t.Logf("review queue, concurrency %d, base %v, item %v, parallel %d, batch %v\n  %s", concurrency, model.base, model.item, cap(model.slots), model.batch, strings.Join(report, "\n  "))
	stop()
}

func rqEnv(name string, fallback int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return n
	}
	return fallback
}

func rqStats(d []time.Duration) string {
	if len(d) == 0 {
		return "none"
	}
	slices.Sort(d)
	at := func(q float64) float64 { return float64(d[int(q*float64(len(d)-1))].Microseconds()) / 1000 }
	return fmt.Sprintf("p50 %.1f p95 %.1f p99 %.1f max %.1f ms (n=%d)", at(.5), at(.95), at(.99), at(1), len(d))
}

// rqStatements lists the statements that took the most time in total.
func rqStatements(spans map[string][]time.Duration, seconds float64) []string {
	type row struct {
		text  string
		total time.Duration
	}
	var rows []row
	for k, d := range spans {
		if !strings.HasPrefix(k, "statement ") {
			continue
		}
		var total time.Duration
		for _, x := range d {
			total += x
		}
		rows = append(rows, row{fmt.Sprintf("%5.1f ms/s, %6.2f ms each, %5.1f/s, %.150s", float64(total.Milliseconds())/seconds, float64(total.Microseconds())/1000/float64(len(d)), float64(len(d))/seconds, k), total})
	}
	slices.SortFunc(rows, func(a, b row) int { return int(b.total - a.total) })
	out := []string{}
	for _, r := range rows[:min(40, len(rows))] {
		out = append(out, r.text)
	}
	return out
}

func rqRow(t *testing.T, p *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	rows, err := p.Query(testContext, sql, args...)
	require.NoError(t, err)
	ms, err := pgx.CollectRows(rows, pgx.RowTo[float64])
	require.NoError(t, err)
	d := make([]time.Duration, len(ms))
	for i, x := range ms {
		d[i] = time.Duration(x * float64(time.Millisecond))
	}
	return rqStats(d)
}

func rqCounters(t *testing.T, p *pgxpool.Pool) [2]float64 {
	t.Helper()
	var out [2]float64
	require.NoError(t, p.QueryRow(testContext, `SELECT xact_commit::float8,pg_wal_lsn_diff(pg_current_wal_insert_lsn(),'0/0')::float8 FROM pg_stat_database WHERE datname=current_database()`).Scan(&out[0], &out[1]))
	return out
}

func rqSearch(ctx context.Context, search func(context.Context) error, readers int, d time.Duration) []time.Duration {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	var mu sync.Mutex
	var out []time.Duration
	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() {
			for ctx.Err() == nil {
				start := time.Now()
				if search(ctx) == nil {
					mu.Lock()
					out = append(out, time.Since(start))
					mu.Unlock()
				}
				time.Sleep(25 * time.Millisecond)
			}
		})
	}
	wg.Wait()
	return out
}

const (
	rqTorrents = `INSERT INTO torrents(info_hash,name,size,private,files_status,files_count,created_at,updated_at)
 SELECT substring(sha256(int4send(i)) from 1 for 20),$3||(i%200)||'.Part.'||i||'.2024.1080p.WEB-DL.H264-GROUP',2000000000,false,'multi',12,now()-$4::interval,now() FROM generate_series($1::int,$2::int) i`
	rqBundles = `INSERT INTO torrent_file_bundles(info_hash,indexes,paths,sizes,extensions,created_at,updated_at)
 SELECT substring(sha256(int4send(i)) from 1 for 20),array_agg(f ORDER BY f),array_agg('Synthetic Harbor/Part '||i||'/Reel '||f||CASE f WHEN 0 THEN '.mkv' ELSE '.srt' END ORDER BY f),
 array_agg(CASE f WHEN 0 THEN 2000000000-11000 ELSE 1000 END::bigint ORDER BY f),array_agg(CASE f WHEN 0 THEN 'mkv' ELSE 'srt' END ORDER BY f),now(),now()
 FROM generate_series($1::int,$2::int) i,generate_series(0,11) f GROUP BY i`
	rqContents = `INSERT INTO torrent_contents(info_hash,content_type,content_source,content_id,size,files_count,seeders,published_at,tsv,created_at,updated_at)
 SELECT substring(sha256(int4send(i)) from 1 for 20),'movie','tmdb',(i%200)::text,2000000000,12,i%50,now()-i*interval '1 minute',to_tsvector('simple','synthetic harbor '||(i%200)||' part '||i||' 2024 1080p'),now(),now() FROM generate_series($1::int,$2::int) i`
)

func rqSeed(t *testing.T, p *pgxpool.Pool, catalogue, pending, history int) {
	t.Helper()
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := p.Exec(testContext, sql, args...)
		require.NoError(t, err)
	}
	// Triggers are off for the bulk load only, so the backlog has a known size.
	for _, table := range []string{"torrents", "torrent_file_bundles", "torrent_contents"} {
		exec(`ALTER TABLE ` + table + ` DISABLE TRIGGER USER`)
	}
	exec(`INSERT INTO metadata_sources(key,name,created_at,updated_at) VALUES('tmdb','TMDB',now(),now()) ON CONFLICT DO NOTHING`)
	exec(`INSERT INTO content(type,source,id,title,release_year,original_language,adult,created_at,updated_at)
 SELECT 'movie','tmdb',i::text,'Synthetic Harbor '||i,2024,'en',false,now(),now() FROM generate_series(0,199) i`)
	for lo := 1; lo <= catalogue; lo += 10000 {
		hi := min(catalogue, lo+9999)
		exec(rqTorrents, lo, hi, "Synthetic.Harbor.", "30 days")
		exec(rqBundles, lo, hi)
		exec(rqContents, lo, hi)
	}
	exec(`INSERT INTO processor_publication_sources(info_hash,revision) SELECT info_hash,1 FROM torrents`)
	exec(`INSERT INTO processor_publication_pending(info_hash,source_revision,enqueued_at)
 SELECT substring(sha256(int4send(i)) from 1 for 20),1,now()-interval '2 days'+i*interval '1 second' FROM generate_series(1,$1::int) i`, pending)
	exec(`INSERT INTO processor_jobs(job_id,info_hash,input_revision,pipeline_revision,epoch,input,source,plan,results,state,outcome,created_at,available_at,finished_at)
 SELECT encode(sha256(int4send(-i)),'hex'),substring(sha256(int4send(i)) from 1 for 20),repeat('a',64),repeat('b',64),0,
 jsonb_build_object('text',repeat(md5(i::text),40)),jsonb_build_object('text',repeat(md5((-i)::text),60)),jsonb_build_object('text',repeat(md5((i+7)::text),60)),'[]',
 'completed','completed',now()-interval '2 days',now()-interval '2 days',now()-interval '1 day'+i*interval '1 second' FROM generate_series(1,$1::int) i`, history)
	for _, table := range []string{"torrents", "torrent_file_bundles", "torrent_contents"} {
		exec(`ALTER TABLE ` + table + ` ENABLE TRIGGER USER`)
	}
	exec(`VACUUM ANALYZE`)
}

// rqFresh stores new torrents through the ordinary triggers at a steady rate.
func rqFresh(ctx context.Context, p *pgxpool.Pool, perSecond int) {
	if perSecond < 1 {
		return
	}
	tick := time.NewTicker(time.Second / time.Duration(perSecond))
	defer tick.Stop()
	for i := 50_000_000; ; i++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		tx, err := p.Begin(testContext)
		if err != nil {
			continue
		}
		ok := true
		for _, q := range []struct {
			sql  string
			args []any
		}{{rqTorrents, []any{i, i, "Synthetic.Fresh.", "0 seconds"}}, {rqBundles, []any{i, i}}, {rqContents, []any{i, i}}} {
			if _, err = tx.Exec(testContext, q.sql, q.args...); err != nil {
				ok = false
				break
			}
		}
		if ok {
			_ = tx.Commit(testContext)
		} else {
			rollback(tx)
		}
	}
}

// rqReviewer is a synthetic review service with a fixed cost model.
type rqReviewer struct {
	base, item           time.Duration
	slots                chan struct{}
	batch                bool
	identity             v1.Identity
	calls, jobs, batches atomic.Int64
}

func (m *rqReviewer) reset() { m.calls.Store(0); m.jobs.Store(0); m.batches.Store(0) }

func (m *rqReviewer) work(n int) {
	m.slots <- struct{}{}
	time.Sleep(m.base + time.Duration(n)*m.item)
	<-m.slots
	m.calls.Add(1)
	m.jobs.Add(int64(n))
}

func (m *rqReviewer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/v1/manifest":
		_ = json.NewEncoder(w).Encode(v1.Manifest{Contract: v1.Contract, Processor: m.identity, Capabilities: []v1.Stage{v1.Classify, v1.Policy}, ConfigurationSchema: json.RawMessage(`{"type":"object","additionalProperties":false}`), Qualification: "synthetic"})
	case r.URL.Path == "/v1/status":
		_ = json.NewEncoder(w).Encode(v1.ServiceStatus{Contract: v1.Contract, Processor: m.identity, State: "ready", InstanceID: "test-instance", StartedAt: "2026-01-01T00:00:00Z"})
	case r.URL.Path == "/v1/process":
		var j v1.Job
		_ = json.NewDecoder(r.Body).Decode(&j)
		m.work(1)
		_ = json.NewEncoder(w).Encode(result(j, "movie"))
	case r.URL.Path == "/v1/process_batch" && m.batch:
		var req v1.BatchRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.work(len(req.Jobs))
		m.batches.Add(1)
		out := v1.BatchResponse{Contract: v1.Contract, Processor: m.identity}
		for _, j := range req.Jobs {
			raw, _ := json.Marshal(result(j, "movie"))
			out.Results = append(out.Results, v1.BatchItemResult{Status: http.StatusOK, Body: raw})
		}
		_ = json.NewEncoder(w).Encode(out)
	default:
		http.NotFound(w, r)
	}
}

// rqTrace times whole transactions and names each by a statement that only
// this kind of transaction runs.
type rqTrace struct {
	mu    sync.Mutex
	open  map[*pgx.Conn]*rqTx
	spans map[string][]time.Duration
}
type rqTx struct {
	kind         string
	began        time.Time // of the running statement
	start, taken time.Time
	last         string
}

func (r *rqTrace) TraceQueryStart(ctx context.Context, c *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	if strings.EqualFold(q.SQL, "begin") {
		r.open[c] = &rqTx{kind: "other", start: time.Now()}
	}
	tx := r.open[c]
	if tx == nil {
		return ctx
	}
	tx.last, tx.began = q.SQL, time.Now()
	for _, k := range [][2]string{
		{"SELECT scan_after FROM processor_control", "scan"},
		{"pg_advisory_xact_lock('processor_jobs'", "claim"},
		{"SELECT prepared_job,state=", "prepare"},
		{"INSERT INTO processor_attempts", "start"},
		{"pg_current_xact_id()", "finish"},
		{"FROM processor_publication_pending p WHERE (p.enqueued_at", "prune"},
	} {
		if strings.Contains(q.SQL, k[0]) {
			tx.kind = k[1]
		}
	}
	return ctx
}

func (r *rqTrace) TraceQueryEnd(_ context.Context, c *pgx.Conn, _ pgx.TraceQueryEndData) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tx := r.open[c]
	if tx == nil {
		return
	}
	now := time.Now()
	if tx.kind == "scan" && tx.taken.IsZero() {
		tx.taken = now
	}
	name := "statement " + tx.kind + ": " + strings.Join(strings.Fields(tx.last), " ")
	r.spans[name] = append(r.spans[name], now.Sub(tx.began))
	if s := strings.ToLower(tx.last); s == "commit" || s == "rollback" {
		r.spans[tx.kind] = append(r.spans[tx.kind], now.Sub(tx.start))
		if tx.kind == "scan" {
			r.spans["scan lock held"] = append(r.spans["scan lock held"], now.Sub(tx.taken))
		}
		delete(r.open, c)
	}
}

func (r *rqTrace) reset() { r.take() }
func (r *rqTrace) take() map[string][]time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.spans
	r.spans = map[string][]time.Duration{}
	return out
}
