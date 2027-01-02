package processors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

// Full-package dependencies for the disposable PostgreSQL runner
//
//   - testContext (context.Context), fixture(t) returning *pgxpool.Pool second,
//     rqSeed(t, pool, catalogue, pending, history) with deterministic hashes,
//     rqReviewer (HTTP handler with identity), rbReviewer, rbChurn, rbPair,
//     rbQuantiles and the same two synthetic policy steps as the mixed test.
//   - NewDefaultConfig, NewStore, Store.SetPublicationConfig and Register.
//     Store uses cfg, Scan, claim, Claim, acceptClaimed, requeueUnusedLease,
//     Prepare, matchesStepSelector, startAttempt, Finish, RunOne, fresh,
//     abandon, reserve, begin, requests.Process, transport and metrics
//     (note, attempts, wait). The restart shares the pool and persisted plan.
//   - Lease (including pending and Plan.Steps), claimed, Receipt, maxClaims,
//     startAttemptSQL, ErrStale, failureReason and rollback(pgx.Tx).
//     Imported lazy, namepolicy, serving and v1 types follow the mixed test
//     and RunOne. The schema needs active lease and source revision triggers.

// TestReviewIsolationBenchmark measures a finite, two-step backlog. Each pair
// gets two new fixtures. Repeat in reverse order to expose warm-cache effects.
// Stock means stock queue operations in the same round-based driver. The
// clock includes admission, idle waits and a sample EXPLAIN. Search and
// catalogue indexing never count as review completions.
func TestReviewIsolationBenchmark(t *testing.T) {
	isolationOptIn(t)
	var reference []string
	for _, factor := range []string{"analyze", "snapshot", "timer", "single", "plain"} {
		t.Run(factor, func(t *testing.T) {
			for pair, order := range [][2]string{{"stock", factor}, {factor, "stock"}} {
				for position, arm := range order {
					t.Run(fmt.Sprintf("%d/%s", pair, arm), func(t *testing.T) {
						report := isolationReport{Factor: factor, Pair: pair, Position: position, Arm: arm}
						got := isolationMeasure(t, &report)
						if reference == nil {
							reference = got
						}
						require.Len(t, got, len(reference))
						for i := range got {
							require.Equal(t, reference[i], got[i], "decision %d", i)
						}
					})
				}
			}
		})
	}
}

func isolationOptIn(t *testing.T) {
	t.Helper()
	if os.Getenv("DH_WAYPOINT_REVIEW_BENCH") != "1" {
		t.Skip("set DH_WAYPOINT_REVIEW_BENCH=1 on a disposable PostgreSQL fixture")
	}
}

type isolationFixture struct {
	seed, pool *pgxpool.Pool
	store      *Store
	restart    func() *Store
	endpoints  map[string]string
}

func newIsolationFixture(t *testing.T) *isolationFixture {
	t.Helper()
	_, seed, _ := fixture(t)
	cfg := seed.Config().Copy()
	cfg.MaxConns = 2 * maxClaims
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	pool, err := pgxpool.NewWithConfig(testContext, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	conf := NewDefaultConfig()
	conf.ScanBatch, conf.Concurrency, conf.PollInterval = 64, maxClaims, time.Second
	conf.PreferMappedMedia, conf.PluginsDir = true, ""
	conf.PayloadVerifierToken = namepolicy.SecretToken(strings.Repeat("verifier", 8))
	reviewers := []*rqReviewer{rbReviewer("synthetic-first"), rbReviewer("synthetic-second")}
	f := &isolationFixture{seed: seed, pool: pool, endpoints: make(map[string]string)}
	f.restart = func() *Store {
		store, err := NewStore(conf, lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }), "synthetic-core-v1")
		require.NoError(t, err)
		require.NoError(t, store.SetPublicationConfig(serving.Config{
			RequiredProcessor:               reviewers[0].identity.ID,
			RequiredProcessorArtifactDigest: reviewers[0].identity.ArtifactDigest,
		}))
		return store
	}
	f.store = f.restart()
	for i, reviewer := range reviewers {
		server := httptest.NewServer(reviewer)
		t.Cleanup(server.Close)
		f.endpoints[reviewer.identity.ID] = server.URL
		_, err := f.store.Register(testContext, reviewer.identity.ID, v1.RegistryWrite{
			Endpoint: server.URL, Mode: "apply", State: "active", Priority: 10 * (i + 1), Configuration: json.RawMessage(`{}`),
		})
		require.NoError(t, err)
	}
	return f
}

type isolationReport struct {
	Factor           string                      `json:"factor"`
	Pair             int                         `json:"pair"`
	Position         int                         `json:"position"`
	Arm              string                      `json:"arm"`
	EarlierJobs      int                         `json:"earlier_jobs"`
	EstimatedJobs    float64                     `json:"planner_rows_before_admission"`
	StartPlan        []string                    `json:"first_lease_explain"`
	Seconds          float64                     `json:"drain_seconds"`
	ReviewsPerSecond float64                     `json:"completed_reviews_per_second"`
	RequestErrors    int                         `json:"review_request_errors"`
	Drain            isolationDrain              `json:"drain"`
	QueueWait        [2]float64                  `json:"queue_wait_ms_p50_p95"`
	Stages           map[string]isolationLatency `json:"stage_ms"`
	Targeted         isolationSearch             `json:"search_targeted"`
	Broad            isolationSearch             `json:"search_broad"`
}

type isolationDrain struct {
	Completed       int     `json:"completed_jobs"`
	Reviewed        int     `json:"completed_with_required_review"`
	Unfinished      int     `json:"unfinished"`
	Pending         int     `json:"pending_outbox"`
	Open            int     `json:"queued_deferred_leased"`
	Failed          int     `json:"failed_jobs"`
	Stale           int     `json:"stale_jobs"`
	OldestJobMS     float64 `json:"oldest_open_job_ms"`
	OldestPendingMS float64 `json:"oldest_outbox_ms"`
	Attempts        int     `json:"attempts"`
	Retries         int     `json:"retries"`
	FailedAttempts  int     `json:"failed_attempts"`
}

type isolationSearch struct {
	Planned int              `json:"planned"`
	Failed  int              `json:"failed_requests"`
	Rows    int              `json:"rows"`
	Latency isolationLatency `json:"successful"`
}

type isolationLatency struct {
	N   int     `json:"n"`
	P50 float64 `json:"p50_ms"`
	P95 float64 `json:"p95_ms"`
}

func isolationTimes(samples []time.Duration) isolationLatency {
	q := rbPair(samples)
	return isolationLatency{N: len(samples), P50: q[0], P95: q[1]}
}

const isolationCohort = 256

// Give both arms the same pre-load statistics. rqSeed or autovacuum may
// refresh them independently. Report the actual estimate, never assume a
// stale plan. Only the analyze treatment repeats this after churn.
const isolationAnalyze = `ANALYZE processor_jobs, processor_attempts, processor_active_leases,
 processor_publication_pending, processor_publication_sources, processor_publication_reviews,
 processor_publication_holds, processor_applications, processor_reprocess_requests`

func isolationMeasure(t *testing.T, out *isolationReport) []string {
	t.Helper()
	f := newIsolationFixture(t)
	_, err := f.seed.Exec(testContext, isolationAnalyze)
	require.NoError(t, err)
	rqSeed(t, f.seed, isolationCohort, isolationCohort, 0)

	// Use the seed pool for both reads so pinning costs no worker slot.
	read, err := f.seed.BeginTx(testContext, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer rollback(read)
	var seeded int
	require.NoError(t, read.QueryRow(testContext, `SELECT count(*) FROM torrents`).Scan(&seeded))
	require.Equal(t, isolationCohort, seeded)
	if out.Arm != "snapshot" {
		require.NoError(t, read.Commit(testContext))
	}
	rbChurn(t, f.pool, 1000)
	if out.Arm == "analyze" {
		_, err = f.pool.Exec(testContext, isolationAnalyze)
		require.NoError(t, err)
	}
	require.NoError(t, f.pool.QueryRow(testContext, `SELECT (SELECT count(*) FROM processor_jobs),
 reltuples::float8 FROM pg_class WHERE oid='processor_jobs'::regclass`).Scan(&out.EarlierJobs, &out.EstimatedJobs))

	ctx, cancel := context.WithTimeout(testContext, 30*time.Second)
	defer cancel()
	spans := make(map[string][]time.Duration)
	stop := make(chan struct{})
	searchDone := make(chan struct{})
	begin := time.Now()
	go func() {
		defer close(searchDone)
		out.Targeted, out.Broad = isolationSearches(f.pool, begin, stop)
	}()
	drainErr := f.run(ctx, out, spans)
	out.Seconds = time.Since(begin).Seconds()
	close(stop)
	out.Drain, err = isolationCounts(f.pool)
	<-searchDone // Search tail latency cannot extend the review denominator.
	require.NoError(t, err)
	out.Stages = make(map[string]isolationLatency)
	for _, stage := range []string{"scan", "wake", "claim", "prepare", "start", "finish"} {
		out.Stages[stage] = isolationTimes(spans[stage])
	}
	out.ReviewsPerSecond = float64(out.Drain.Reviewed) / out.Seconds
	out.QueueWait = rbQuantiles(t, f.pool, `SELECT a.queue_wait_ms::float8 FROM processor_attempts a
 JOIN processor_jobs j USING(job_id) WHERE j.input<>'{}'`)
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	fmt.Println("REVIEW_ISOLATION " + string(raw))

	// Emit the evidence even if a timeout or a dropped job invalidates a run.
	require.NoError(t, drainErr)
	require.Equal(t, isolationCohort, out.Drain.Completed)
	require.Equal(t, isolationCohort, out.Drain.Reviewed)
	require.Zero(t, out.Drain.Open+out.Drain.Pending+out.Drain.Failed+out.Drain.Stale)
	require.Positive(t, out.Targeted.Rows)
	require.Positive(t, out.Broad.Rows)
	return isolationDecisions(t, f.pool)
}

// One completed review is a completed job with its required decision saved,
// approved or refused. Neither a second step nor a retry is another review.
func isolationCounts(pool *pgxpool.Pool) (d isolationDrain, err error) {
	err = pool.QueryRow(testContext, `WITH jobs AS (
 SELECT job_id, info_hash, state, created_at, state IN ('queued','leased','deferred') AS open
 FROM processor_jobs WHERE input<>'{}'
), calls AS (
 SELECT job_id, processor_id, stage, count(*) AS n, count(*) FILTER (WHERE outcome='failed') AS failures
 FROM processor_attempts JOIN jobs USING(job_id) GROUP BY job_id, processor_id, stage
)
SELECT count(*) FILTER (WHERE state='completed'),
 count(DISTINCT info_hash) FILTER (WHERE state='completed' AND EXISTS (
   SELECT 1 FROM processor_publication_reviews r WHERE r.job_id=jobs.job_id AND r.info_hash=jobs.info_hash AND r.processor_id='synthetic-first')),
 count(*) FILTER (WHERE open), count(*) FILTER (WHERE state='failed'), count(*) FILTER (WHERE state='stale'),
 coalesce(1000*extract(epoch FROM statement_timestamp()-(min(created_at) FILTER (WHERE open))),0)::float8,
 (SELECT count(*) FROM processor_publication_pending),
 (SELECT coalesce(1000*extract(epoch FROM statement_timestamp()-min(enqueued_at)),0)::float8 FROM processor_publication_pending),
 (SELECT coalesce(sum(n),0)::bigint FROM calls), (SELECT coalesce(sum(n-1),0)::bigint FROM calls),
 (SELECT coalesce(sum(failures),0)::bigint FROM calls) FROM jobs`).Scan(
		&d.Completed, &d.Reviewed, &d.Open, &d.Failed, &d.Stale, &d.OldestJobMS, &d.Pending, &d.OldestPendingMS,
		&d.Attempts, &d.Retries, &d.FailedAttempts)
	d.Unfinished = isolationCohort - d.Reviewed
	return d, err
}

// Compare each decision including refusals and holds. Job IDs can include
// ephemeral test server addresses. Timings and lease generations also vary.
func isolationDecisions(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(testContext, `SELECT jsonb_build_array(encode(j.info_hash,'hex'),r.processor_id,
 r.source_revision,r.policy_contract,r.approved,r.release_audio_v1,j.outcome,
 EXISTS (SELECT 1 FROM processor_publication_holds h WHERE h.info_hash=j.info_hash AND h.held))::text
 FROM processor_jobs j JOIN processor_publication_reviews r USING(job_id,info_hash)
 WHERE j.input<>'{}' AND j.state='completed' ORDER BY j.info_hash,r.processor_id,r.source_revision`)
	require.NoError(t, err)
	decisions, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.NotEmpty(t, decisions)
	return decisions
}

// One issuer owns the order. Hold the round width and reviewer concurrency
// constant even when it takes eight separate transactions to fill a round.
func (f *isolationFixture) claims(ctx context.Context, single bool, spans map[string][]time.Duration) ([]*Lease, error) {
	var round []*Lease
	for len(round) < maxClaims {
		n := maxClaims
		if single {
			n = 1
		}
		turn, cancel := context.WithTimeout(ctx, time.Second)
		begin := time.Now()
		got, err := f.store.claim(turn, n)
		elapsed := time.Since(begin)
		cancel()
		if err != nil {
			return nil, err
		}
		if len(got) == 0 {
			break
		}
		spans["claim"] = append(spans["claim"], elapsed)
		round = append(round, got...)
		if len(got) < n {
			break
		}
	}
	return round, nil
}

// Scan returns after the admission commit and wakeWorkers. Model one idle
// consumer which either acts on that signal or checks at its next poll.
// No sleeps on a busy queue, no modification of worker notification hooks.
func (f *isolationFixture) run(ctx context.Context, out *isolationReport, spans map[string][]time.Duration) error {
	admitted := 0
	var ready time.Time
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !ready.IsZero() {
			spans["wake"] = append(spans["wake"], time.Since(ready))
			ready = time.Time{}
		}
		leases, err := f.claims(ctx, out.Arm == "single", spans)
		if err != nil {
			return err
		}
		if len(leases) == 0 {
			poll := f.store.cfg.PollInterval
			if admitted == isolationCohort {
				var deferred bool
				if err := f.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM processor_jobs WHERE state='deferred')`).Scan(&deferred); err != nil {
					return err
				}
				if !deferred {
					return nil
				}
			} else {
				idle := time.Now()
				n, err := f.store.Scan(ctx)
				ready = time.Now()
				elapsed := ready.Sub(idle)
				spans["scan"] = append(spans["scan"], elapsed)
				if err != nil {
					return err
				}
				admitted += n
				if n == 0 || admitted > isolationCohort {
					return fmt.Errorf("unexpected admission of %d at %d/%d", n, admitted, isolationCohort)
				}
				if out.Arm != "timer" {
					continue
				}
				poll -= elapsed % poll
			}
			select {
			case <-time.After(poll):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		if out.StartPlan == nil {
			// An equivalent plain predicate can still use the primary key.
			// Show a sample plan instead of claiming a scan was forced.
			sql := startAttemptSQL
			if out.Arm == "plain" {
				sql = isolationPlainStart
			}
			rows, err := f.pool.Query(ctx, "EXPLAIN (COSTS OFF) "+sql, leases[0].ID, leases[0].Generation)
			if err != nil {
				return err
			}
			out.StartPlan, err = pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
		}

		var wg sync.WaitGroup
		steps := make([]isolationStep, len(leases))
		for i, lease := range leases {
			wg.Go(func() { steps[i] = f.review(ctx, *lease, out.Arm == "plain") })
		}
		wg.Wait()
		var roundErr error
		for _, step := range steps {
			if step.requestError {
				out.RequestErrors++
			}
			if step.err != nil {
				roundErr = step.err
				continue
			}
			spans["prepare"] = append(spans["prepare"], step.prepare)
			spans["start"] = append(spans["start"], step.start)
			spans["finish"] = append(spans["finish"], step.finish)
		}
		if roundErr != nil {
			return roundErr
		}
	}
}

type isolationStep struct {
	prepare, start, finish time.Duration
	requestError           bool
	err                    error
}

// Only the two local, matching HTTP steps generated by this fixture are
// supported. Fail closed on any other route, saved finish or retry budget.
func (f *isolationFixture) review(ctx context.Context, l Lease, plain bool) (sample isolationStep) {
	s := f.store
	bounded, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	begin := time.Now()
	j, err := s.Prepare(bounded, l)
	sample.prepare = time.Since(begin)
	if err != nil {
		sample.err = err
		return
	}
	entry := l.Plan.Steps[l.Step].Entry
	match, err := s.matchesStepSelector(l)
	if err != nil || !match || l.pending != nil || l.StepAttempts >= s.cfg.MaxAttempts ||
		(entry.Driver != "" && entry.Driver != v1.DriverHTTP) || entry.AuthEnv != "" ||
		entry.Endpoint == "" || entry.Endpoint != f.endpoints[entry.ID] {
		sample.err = fmt.Errorf("unexpected synthetic route at step %d", l.Step)
		return
	}
	begin = time.Now()
	if plain {
		sample.err = isolationStart(bounded, s, l)
	} else {
		sample.err = s.startAttempt(bounded, l)
	}
	sample.start = time.Since(begin)
	if sample.err != nil {
		return
	}
	r, err := s.requests.Process(bounded, s.transport, entry.Endpoint, entry.AuthEnv, j)
	if err != nil {
		sample.requestError = true
		r = v1.Result{Binding: j.Binding, Outcome: v1.Failed, Reasons: []string{failureReason(err)}, Evidence: []v1.Evidence{}}
	}
	raw, err := json.Marshal(append(l.Results, Receipt{Result: r, Candidates: j.Input.Candidates}))
	if err != nil || len(raw) > 100000 {
		sample.err = fmt.Errorf("unexpected synthetic response at step %d", l.Step)
		return
	}
	begin = time.Now()
	sample.err = s.Finish(ctx, l, j, r, true)
	sample.finish = time.Since(begin)
	return
}

// Test-only counterpart of startAttempt. Only the lease predicate changes.
// Retain the generation and expiry fences, attempt insert and accounting.
const isolationPlainStart = `UPDATE processor_jobs SET attempts=attempts+1,step_attempts=step_attempts+1 WHERE job_id=$1 AND lease_generation=$2
 AND state='leased' AND lease_until>clock_timestamp()`

func isolationStart(ctx context.Context, s *Store, l Lease) error {
	release, err := s.reserve(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	tag, err := tx.Exec(ctx, isolationPlainStart, l.ID, l.Generation)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrStale
	}
	st := l.Plan.Steps[l.Step]
	wait := max(0, time.Since(l.AvailableAt).Seconds())
	_, err = tx.Exec(ctx, `INSERT INTO processor_attempts(job_id,lease_generation,processor_id,generation,stage,queue_wait_ms) VALUES($1,$2,$3,$4,$5,$6)`, l.ID, l.Generation, st.Entry.ID, st.Entry.ExecutionGeneration, string(st.Stage), wait*1000)
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	gen := strconv.FormatInt(st.Entry.ExecutionGeneration, 10)
	s.metrics.note(st.Entry.ID, gen)
	s.metrics.attempts.WithLabelValues(st.Entry.ID, gen).Inc()
	s.metrics.wait.WithLabelValues(st.Entry.ID, gen, string(st.Stage)).Observe(wait)
	return nil
}

// Fixed offered rate, independent of completions. Each slot offers both
// classes in alternating launch order. Count pool wait and consume all rows.
// A longer drain gets more slots, each with the same two-second deadline.
func isolationSearches(pool *pgxpool.Pool, begin time.Time, stop <-chan struct{}) (isolationSearch, isolationSearch) {
	const query = `SELECT c.info_hash FROM torrent_contents c JOIN torrents t USING(info_hash)
 WHERE c.content_type='movie' AND c.tsv @@ plainto_tsquery('simple',$1)
 AND NOT EXISTS (SELECT 1 FROM processor_publication_holds h WHERE h.info_hash=c.info_hash AND h.held)
 ORDER BY (EXISTS (SELECT 1 FROM processor_publication_reviews r WHERE r.info_hash=c.info_hash AND r.approved)) DESC,
 c.published_at DESC, c.info_hash ASC LIMIT 100`
	var wg sync.WaitGroup
	var mu sync.Mutex
	var counts [2]isolationSearch
	var times [2][]time.Duration
	for slot := 0; ; slot++ {
		at := begin.Add(time.Duration(slot) * 50 * time.Millisecond)
		select {
		case <-stop:
			wg.Wait()
			for i := range counts {
				counts[i].Latency = isolationTimes(times[i])
				counts[i].Planned = slot
			}
			return counts[0], counts[1]
		case <-time.After(time.Until(at)):
		}
		terms := [2]string{fmt.Sprintf("harbor %d", slot*37%200), "harbor"}
		for offset := range terms {
			i := (slot + offset) % 2
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(testContext, 2*time.Second)
				defer cancel()
				start := time.Now()
				rows, err := pool.Query(ctx, query, terms[i])
				var hits [][]byte
				if err == nil {
					hits, err = pgx.CollectRows(rows, pgx.RowTo[[]byte])
				}
				elapsed := time.Since(start)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					counts[i].Failed++
					return
				}
				counts[i].Rows += len(hits)
				times[i] = append(times[i], elapsed)
			})
		}
	}
}

// Keep the other two leases occupied so the canceled and expired lease is
// the only candidate for each successive claim. No timing race or sleep.
func TestReviewIsolationLeasesPostgres(t *testing.T) {
	isolationOptIn(t)
	f := newIsolationFixture(t)
	rqSeed(t, f.seed, 3, 3, 0)
	ctx, cancel := context.WithTimeout(testContext, 15*time.Second)
	defer cancel()
	for admitted := 0; admitted < 3; {
		n, err := f.store.Scan(ctx)
		require.NoError(t, err)
		require.Positive(t, n)
		admitted += n
	}

	lock, err := f.seed.Begin(ctx)
	require.NoError(t, err)
	defer rollback(lock)
	var oldest string
	require.NoError(t, lock.QueryRow(ctx, `SELECT job_id FROM processor_jobs WHERE state='queued'
 ORDER BY available_at,created_at,job_id LIMIT 1 FOR UPDATE`).Scan(&oldest))
	turn, endTurn := context.WithTimeout(ctx, time.Second)
	others, err := f.store.claim(turn, 2)
	endTurn()
	require.NoError(t, err)
	require.Len(t, others, 2)
	require.NotEqual(t, others[0].ID, others[1].ID)
	for _, other := range others {
		require.NotEqual(t, oldest, other.ID)
	}
	require.NoError(t, lock.Rollback(ctx))

	// Cancel after commit but before the waiting caller accepts delivery.
	caller, cancelCaller := context.WithCancel(ctx)
	leased, err := f.store.Claim(caller)
	cancelCaller()
	require.NoError(t, err)
	require.NotNil(t, leased)
	require.Equal(t, oldest, leased.ID)
	got, err := f.store.acceptClaimed(caller, claimed{lease: leased})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
	var clean bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state='queued' AND lease_until IS NULL AND attempts=0
 AND NOT EXISTS (SELECT 1 FROM processor_attempts WHERE job_id=$1) FROM processor_jobs WHERE job_id=$1`, oldest).Scan(&clean))
	require.True(t, clean)

	active, err := f.store.Claim(ctx)
	require.NoError(t, err)
	require.NotNil(t, active)
	require.Equal(t, oldest, active.ID)
	require.Greater(t, active.Generation, leased.Generation)
	job, err := f.store.Prepare(ctx, *active)
	require.NoError(t, err)
	require.NoError(t, f.store.startAttempt(ctx, *active))
	require.ErrorIs(t, f.store.requeueUnusedLease(ctx, *active), ErrStale)

	// Simulate loss of the worker after recording an attempt. Only move this
	// lease deadline. Claim must reap the unfinished attempt on its own.
	tag, err := f.pool.Exec(ctx, `UPDATE processor_jobs SET lease_until=clock_timestamp()-interval '1 second'
 WHERE job_id=$1 AND lease_generation=$2 AND state='leased'`, oldest, active.Generation)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	require.ErrorIs(t, isolationStart(ctx, f.store, *active), ErrStale)
	restarted := f.restart()
	recovered, err := restarted.Claim(ctx)
	require.NoError(t, err)
	require.NotNil(t, recovered)
	require.Equal(t, oldest, recovered.ID)
	require.Greater(t, recovered.Generation, active.Generation)
	require.ErrorIs(t, f.store.startAttempt(ctx, *active), ErrStale)
	require.ErrorIs(t, isolationStart(ctx, f.store, *active), ErrStale)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT finished_at IS NOT NULL AND outcome='failed' AND reason='lease_expired'
 FROM processor_attempts WHERE job_id=$1 AND lease_generation=$2`, oldest, active.Generation).Scan(&clean))
	require.True(t, clean)
	again, err := restarted.Prepare(ctx, *recovered)
	require.NoError(t, err)
	require.Equal(t, job.Binding.JobID, again.Binding.JobID)
	require.NoError(t, restarted.requeueUnusedLease(ctx, *recovered))
	for range 2 {
		ran, err := restarted.RunOne(ctx)
		require.NoError(t, err)
		require.True(t, ran)
	}
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state='completed' AND attempts=3 AND
 (SELECT count(*) FROM processor_publication_reviews WHERE job_id=$1 AND processor_id='synthetic-first')=1
 FROM processor_jobs WHERE job_id=$1`, oldest).Scan(&clean))
	require.True(t, clean)

	isolationInvalidate(t, ctx, f, *others[0])
	require.NoError(t, f.store.requeueUnusedLease(ctx, *others[1]))
}

func isolationInvalidate(t *testing.T, ctx context.Context, f *isolationFixture, l Lease) {
	t.Helper()
	// The same source trigger must invalidate inside the transaction, leave
	// no pending work on rollback and reject a frozen job after commit.
	const change = `UPDATE torrents SET size=size+1 WHERE info_hash=$1`
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer rollback(tx)
	_, err = tx.Exec(ctx, change, l.Hash)
	require.NoError(t, err)
	_, err = f.store.fresh(ctx, tx, l, "")
	require.ErrorIs(t, err, ErrStale)
	var pending bool
	const advanced = `SELECT EXISTS (SELECT 1 FROM processor_publication_pending p
 JOIN processor_publication_sources s USING(info_hash)
 WHERE p.info_hash=$1 AND p.source_revision=s.revision AND s.revision>$2)`
	require.NoError(t, tx.QueryRow(ctx, advanced, l.Hash, l.PublicationRevision).Scan(&pending))
	require.True(t, pending)
	require.NoError(t, tx.Rollback(ctx))
	require.NoError(t, f.pool.QueryRow(ctx, advanced, l.Hash, l.PublicationRevision).Scan(&pending))
	require.False(t, pending)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM processor_publication_pending WHERE info_hash=$1)`, l.Hash).Scan(&pending))
	require.False(t, pending)
	_, err = f.store.Prepare(ctx, l)
	require.NoError(t, err)

	_, err = f.pool.Exec(ctx, change, l.Hash)
	require.NoError(t, err)
	_, err = f.store.Prepare(ctx, l)
	require.ErrorIs(t, err, ErrStale)
	_, err = f.pool.Exec(ctx, `DELETE FROM processor_publication_pending WHERE info_hash=$1`, l.Hash)
	require.NoError(t, err)
	f.store.abandon(ctx, l, "source_changed")
	require.NoError(t, f.pool.QueryRow(ctx, advanced, l.Hash, l.PublicationRevision).Scan(&pending))
	require.True(t, pending)
	var stale bool
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state='stale' AND lease_until IS NULL AND
 NOT EXISTS (SELECT 1 FROM processor_publication_reviews WHERE job_id=$1) FROM processor_jobs WHERE job_id=$1`, l.ID).Scan(&stale))
	require.True(t, stale)
}
