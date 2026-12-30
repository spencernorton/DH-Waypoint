package processors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

const frParentLock = `SELECT 1 FROM torrents WHERE info_hash=$1 FOR UPDATE`

// frSetup queues one torrent for a required reviewer.
func frSetup(t *testing.T) (*Store, *pgxpool.Pool, *service, []byte) {
	t.Helper()
	s, p, svc := reviewerFixture(t)
	requireReviewer(t, s, svc)
	h := seedTorrent(t, p, 77, "movie")
	require.Equal(t, 1, scanned(t, s))
	return s, p, svc, h
}

// frAnswered is a lease whose service has answered.
func frAnswered(t *testing.T, s *Store) (Lease, v1.Job) {
	t.Helper()
	l, err := s.Claim(testContext)
	require.NoError(t, err)
	require.NotNil(t, l)
	j, err := s.Prepare(testContext, *l)
	require.NoError(t, err)
	require.NoError(t, s.startAttempt(testContext, *l))
	return *l, j
}

// frShort leaves the lease only a moment to retry in. The deadline the
// database enforces is unchanged.
func frShort(l Lease) Lease {
	l.deadline = time.Now().Add(finishReserve + 400*time.Millisecond)
	return l
}

type frState struct {
	State, Reason, Outcome           string
	Attempts, StepAttempts           int
	Saved                            bool
	AttemptRows, Applied, Approved   int
	AttemptOutcome, Prepared, Result string
}

func frRead(t *testing.T, p *pgxpool.Pool) (x frState) {
	t.Helper()
	require.NoError(t, p.QueryRow(testContext, `SELECT state,reason,outcome,attempts,step_attempts,COALESCE(prepared_job->'finish_pending' IS NOT NULL,false),
 (SELECT count(*) FROM processor_attempts),(SELECT count(*) FROM processor_applications),
 (SELECT count(*) FROM processor_publication_reviews WHERE approved),
 COALESCE((SELECT string_agg(outcome,',' ORDER BY lease_generation) FROM processor_attempts),''),
 COALESCE(prepared_job::text,''),results::text FROM processor_jobs`).
		Scan(&x.State, &x.Reason, &x.Outcome, &x.Attempts, &x.StepAttempts, &x.Saved, &x.AttemptRows, &x.Applied, &x.Approved, &x.AttemptOutcome, &x.Prepared, &x.Result))
	return x
}

func frDue(t *testing.T, p *pgxpool.Pool) {
	t.Helper()
	_, err := p.Exec(testContext, `UPDATE processor_jobs SET available_at=clock_timestamp() WHERE state='deferred'`)
	require.NoError(t, err)
}

func frEvents(s *Store, event string) float64 {
	return testutil.ToFloat64(s.metrics.finishes.WithLabelValues(event))
}

// frWait waits until Finish has given up n transactions.
func frWait(t *testing.T, s *Store, n float64) {
	t.Helper()
	require.Eventually(t, func() bool { return frEvents(s, "retried") >= n }, 10*time.Second, 5*time.Millisecond)
}

func TestFinishOutlastsLockedParentWithoutSecondInference(t *testing.T) {
	s, p, svc, h := frSetup(t)
	holder := lwHold(t, p)
	lwLock(t, holder, frParentLock, h)
	start := time.Now()
	done := make(chan error, 1)
	go func() { _, err := s.RunOne(testContext); done <- err }()
	frWait(t, s, 1)
	// An operator's registry change gets its lock between two attempts.
	admin, cancel := context.WithTimeout(testContext, finishAttemptTimeout)
	defer cancel()
	var epoch int64
	require.NoError(t, p.QueryRow(admin, `SELECT epoch FROM processor_control WHERE singleton FOR UPDATE`).Scan(&epoch))
	require.Zero(t, frRead(t, p).Approved, "nothing is approved while the source is locked")
	time.Sleep(time.Until(start.Add(finishAttemptTimeout + 500*time.Millisecond)))
	rollback(holder)
	require.NoError(t, lwRecv(t, done))
	x := frRead(t, p)
	require.Equal(t, "completed", x.State)
	require.Equal(t, []int{1, 1, 1, 1}, []int{x.Attempts, x.AttemptRows, x.Applied, x.Approved})
	require.Equal(t, "completed", x.AttemptOutcome)
	require.EqualValues(t, 1, svc.calls.Load())
}

func TestFinishSavesBlockedResultAndAppliesItAfterRestart(t *testing.T) {
	s, p, svc, h := frSetup(t)
	holder := lwHold(t, p)
	lwLock(t, holder, frParentLock, h)
	l, j := frAnswered(t, s)
	err := s.Finish(testContext, frShort(l), j, policyResult(j), true)
	require.ErrorIs(t, err, errFinishPending)
	x := frRead(t, p)
	require.Equal(t, "deferred", x.State)
	require.Equal(t, "finish_pending", x.Reason)
	require.Empty(t, x.Outcome)
	require.True(t, x.Saved)
	require.Zero(t, x.StepAttempts, "the service answered, so its budget is untouched")
	require.Equal(t, "completed", x.AttemptOutcome)
	require.Zero(t, x.Applied)
	require.Zero(t, x.Approved)
	require.Equal(t, "[]", x.Result)
	require.ErrorIs(t, s.Finish(testContext, l, j, policyResult(j), true), ErrStale, "the old lease is over")
	export, err := s.ExportJob(testContext, l.ID)
	require.NoError(t, err)
	raw, err := json.Marshal(export)
	require.NoError(t, err)
	require.NotContains(t, string(raw), `"finish_pending":`, "the export contract is unchanged")

	// Still blocked: it is saved again and keeps its first date.
	restarted, err := NewStore(s.cfg, s.pool, s.policy)
	require.NoError(t, err)
	requireReviewer(t, restarted, svc)
	frDue(t, p)
	again, err := restarted.Claim(testContext)
	require.NoError(t, err)
	require.NotNil(t, again.pending)
	since := again.pending.Since
	j, err = restarted.Prepare(testContext, *again)
	require.NoError(t, err)
	require.ErrorIs(t, restarted.Finish(testContext, frShort(*again), j, again.pending.Result, false), errFinishPending)
	rollback(holder)
	frDue(t, p)
	last, err := restarted.Claim(testContext)
	require.NoError(t, err)
	require.Equal(t, 1, last.pending.Tries)
	require.True(t, since.Equal(last.pending.Since))
	require.NoError(t, restarted.failPreparation(testContext, *last), "a local failure keeps the saved result")
	frDue(t, p)
	run(t, restarted)
	x = frRead(t, p)
	require.Equal(t, "completed", x.State)
	require.Equal(t, "completed", x.Outcome)
	require.Empty(t, x.Prepared)
	require.Equal(t, []int{1, 1, 1, 1}, []int{x.Attempts, x.AttemptRows, x.Applied, x.Approved})
	require.Zero(t, svc.calls.Load(), "the saved result is applied without asking the service")
	require.Equal(t, 1.0, frEvents(restarted, "recovered"))
}

func TestFinishSavedResultLosesToChangedAuthority(t *testing.T) {
	for name, change := range map[string]string{
		"source":  `UPDATE torrents SET name='Synthetic.Cobalt.2024.1080p.WEB-DL.H264-GROUP.mkv'`,
		"private": `UPDATE torrents SET private=true`,
	} {
		t.Run(name, func(t *testing.T) {
			s, p, svc, h := frSetup(t)
			holder := lwHold(t, p)
			lwLock(t, holder, frParentLock, h)
			l, j := frAnswered(t, s)
			require.ErrorIs(t, s.Finish(testContext, frShort(l), j, policyResult(j), true), errFinishPending)
			rollback(holder)
			_, err := p.Exec(testContext, change)
			require.NoError(t, err)
			frDue(t, p)
			_, err = s.RunOne(testContext)
			require.ErrorIs(t, err, ErrStale)
			x := frRead(t, p)
			require.Equal(t, "stale", x.State)
			require.Zero(t, x.Applied)
			require.Zero(t, x.Approved)
			require.Zero(t, svc.calls.Load())
			require.Equal(t, 1, reviewStateOf(t, p, h).Pending, "the torrent waits for a new review")
		})
	}
}

// Whatever changes while Finish waits is seen by its next transaction.
func TestFinishRechecksBeforeEveryRetry(t *testing.T) {
	const renamed = `UPDATE torrents SET name='Synthetic.Cobalt.2024.1080p.WEB-DL.H264-GROUP.mkv' WHERE info_hash=$1`
	for _, tc := range []struct {
		name, state, reason string
		change              func(*testing.T, *Store, *pgxpool.Pool, pgx.Tx, Lease)
		want                error
	}{
		{"source", "stale", "source_changed", func(t *testing.T, _ *Store, _ *pgxpool.Pool, holder pgx.Tx, l Lease) {
			lwLock(t, holder, renamed, l.Hash)
			require.NoError(t, holder.Commit(testContext))
		}, nil},
		{"registry", "stale", "registry_changed", func(t *testing.T, s *Store, _ *pgxpool.Pool, holder pgx.Tx, l Lease) {
			paused, entry := "paused", l.Plan.Steps[0].Entry
			require.NoError(t, s.Control(testContext, entry.ID, v1.RegistryControl{ExpectedGeneration: entry.Generation, State: &paused}))
			rollback(holder)
		}, ErrStale},
		{"operator_cancel", "canceled", "operator_canceled", func(t *testing.T, s *Store, _ *pgxpool.Pool, holder pgx.Tx, l Lease) {
			state, err := s.Cancel(testContext, l.ID)
			require.NoError(t, err)
			require.Equal(t, "canceled", state)
			rollback(holder)
		}, ErrStale},
		{"expired", "leased", "", func(t *testing.T, _ *Store, p *pgxpool.Pool, holder pgx.Tx, l Lease) {
			_, err := p.Exec(testContext, `UPDATE processor_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE job_id=$1`, l.ID)
			require.NoError(t, err)
			rollback(holder)
		}, ErrStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, _, h := frSetup(t)
			l, j := frAnswered(t, s)
			holder := lwHold(t, p)
			lwLock(t, holder, frParentLock, h)
			done := make(chan error, 1)
			go func() { done <- s.Finish(testContext, l, j, policyResult(j), true) }()
			frWait(t, s, 1)
			tc.change(t, s, p, holder, l)
			require.ErrorIs(t, lwRecv(t, done), tc.want)
			x := frRead(t, p)
			require.Equal(t, tc.state, x.State)
			require.Equal(t, tc.reason, x.Reason)
			require.Zero(t, x.Applied)
			require.Zero(t, x.Approved)
			require.False(t, x.Saved)
		})
	}
}

func TestFinishStopsPromptlyWhenWorkerIsCanceled(t *testing.T) {
	for _, failed := range []bool{false, true} {
		name := map[bool]string{false: "answer_is_saved", true: "canceled_request_is_not"}[failed]
		t.Run(name, func(t *testing.T) {
			s, p, _, h := frSetup(t)
			l, j := frAnswered(t, s)
			r := policyResult(j)
			if failed {
				r = v1.Result{Binding: j.Binding, Outcome: v1.Failed, Reasons: []string{"transport_failed"}}
			}
			holder := lwHold(t, p)
			lwLock(t, holder, frParentLock, h)
			ctx, cancel := context.WithCancel(testContext)
			done := make(chan error, 1)
			go func() { done <- s.Finish(ctx, l, j, r, !failed) }()
			frWait(t, s, 1)
			start := time.Now()
			cancel()
			require.Error(t, lwRecv(t, done))
			require.Less(t, time.Since(start), finishSaveTimeout+time.Second)
			x := frRead(t, p)
			require.Equal(t, !failed, x.Saved)
			require.Equal(t, map[bool]string{false: "deferred", true: "leased"}[failed], x.State)
			require.Zero(t, x.Applied)
			require.Zero(t, x.Approved)
		})
	}
}

func TestFinishFailsClosedAfterItsRetryWindow(t *testing.T) {
	s, p, svc, h := frSetup(t)
	holder := lwHold(t, p)
	lwLock(t, holder, frParentLock, h)
	l, j := frAnswered(t, s)
	require.ErrorIs(t, s.Finish(testContext, frShort(l), j, policyResult(j), true), errFinishPending)
	_, err := p.Exec(testContext, `UPDATE processor_jobs SET prepared_job=jsonb_set(prepared_job,'{finish_pending,since}',to_jsonb(now()-interval '3 hours'))`)
	require.NoError(t, err)
	frDue(t, p)
	again, err := s.Claim(testContext)
	require.NoError(t, err)
	j, err = s.Prepare(testContext, *again)
	require.NoError(t, err)
	err = s.Finish(testContext, frShort(*again), j, again.pending.Result, false)
	require.ErrorContains(t, err, "finish_retry_exhausted")
	x := frRead(t, p)
	require.Equal(t, "failed", x.State)
	require.Equal(t, "finish_retry_exhausted", x.Reason)
	require.Equal(t, "completed", x.AttemptOutcome, "the model is not blamed")
	require.False(t, x.Saved)
	require.NotEmpty(t, x.Prepared)
	require.Zero(t, x.Applied)
	require.Zero(t, x.Approved)
	require.Zero(t, svc.calls.Load())
	require.Equal(t, 1.0, frEvents(s, "exhausted"))
	worked, err := s.RunOne(testContext)
	require.NoError(t, err)
	require.False(t, worked)
}

// frObserver counts what reaches the blocklist.
type frObserver struct {
	csamblocklist.Manager
	seen atomic.Int64
}

func (o *frObserver) Observe(context.Context, string, ...protocol.InfoHash) { o.seen.Add(1) }

func frExcluded(j v1.Job) v1.Result {
	return v1.Result{Binding: j.Binding, Outcome: v1.Excluded, Proposal: &v1.Proposal{Exclusion: &v1.Exclusion{Scope: "publication", Reason: "csam_match"}}}
}

// The store never keeps this exclusion's reason, so the job is asked again
// and the block is applied in full.
func TestFinishNeverSavesBlockingExclusionReason(t *testing.T) {
	s, p, _ := fixture(t)
	svc := newService(t, "synthetic-reviewer", []v1.Stage{v1.Policy}, frExcluded)
	register(t, s, svc)
	observer := &frObserver{}
	s.SetCSAMBlocklist(observer)
	h := seedTorrent(t, p, 78, "movie")
	require.Equal(t, 1, scanned(t, s))
	holder := lwHold(t, p)
	lwLock(t, holder, frParentLock, h)
	l, j := frAnswered(t, s)
	require.ErrorIs(t, s.Finish(testContext, frShort(l), j, frExcluded(j), true), errFinishPending)
	x := frRead(t, p)
	require.Equal(t, "deferred", x.State)
	require.False(t, x.Saved)
	require.NotContains(t, x.Prepared+x.Result, "csam")
	require.Zero(t, x.StepAttempts)
	require.Zero(t, observer.seen.Load())
	rollback(holder)
	frDue(t, p)
	run(t, s)
	require.EqualValues(t, 1, svc.calls.Load())
	require.EqualValues(t, 1, observer.seen.Load())
	var held bool
	require.NoError(t, p.QueryRow(testContext, `SELECT held FROM processor_publication_holds WHERE info_hash=$1`, h).Scan(&held))
	require.True(t, held)
	require.Zero(t, frRead(t, p).Approved)
}

// frConn loses the connection at the first commit after it is armed: before
// the server sees it, or after the server has answered it.
type frConn struct {
	net.Conn
	armed *atomic.Bool
	land  bool
	lost  bool
}

func (c *frConn) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("commit")) && c.armed.CompareAndSwap(true, false) {
		if !c.land {
			_ = c.Conn.Close()
			return 0, io.ErrUnexpectedEOF
		}
		c.lost = true
	}
	return c.Conn.Write(b)
}

func (c *frConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.lost && err == nil {
		_ = c.Conn.Close()
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestFinishAppliesOnceWhenCommitReplyIsLost(t *testing.T) {
	for _, land := range []bool{true, false} {
		name := map[bool]string{true: "committed", false: "not_committed"}[land]
		t.Run(name, func(t *testing.T) {
			s, p, _ := fixture(t)
			register(t, s, newService(t, "synthetic-reviewer", []v1.Stage{v1.Policy}, frExcluded))
			h := seedTorrent(t, p, 79, "movie")
			require.Equal(t, 1, scanned(t, s))
			_, err := p.Exec(testContext, `CREATE TABLE finish_audit(job_id text);
 CREATE FUNCTION finish_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO finish_audit VALUES(NEW.job_id); RETURN NEW; END $$;
 CREATE TRIGGER finish_audit AFTER INSERT OR UPDATE ON processor_applications FOR EACH ROW EXECUTE FUNCTION finish_audit()`)
			require.NoError(t, err)
			armed := &atomic.Bool{}
			cfg := p.Config()
			cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
				return &frConn{Conn: conn, armed: armed, land: land}, err
			}
			pool, err := pgxpool.NewWithConfig(testContext, cfg)
			require.NoError(t, err)
			t.Cleanup(pool.Close)
			flaky, err := NewStore(s.cfg, lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }), s.policy)
			require.NoError(t, err)
			observer := &frObserver{}
			flaky.SetCSAMBlocklist(observer)
			l, j := frAnswered(t, flaky)
			armed.Store(true)
			require.NoError(t, flaky.Finish(testContext, l, j, frExcluded(j), true))
			require.False(t, armed.Load(), "the commit was interrupted")
			require.Equal(t, 1.0, frEvents(flaky, "retried"))
			require.Equal(t, map[bool]float64{true: 1, false: 0}[land], frEvents(flaky, "confirmed"))
			var applied, held int
			require.NoError(t, p.QueryRow(testContext, `SELECT (SELECT count(*) FROM finish_audit),(SELECT count(*) FROM processor_publication_holds WHERE info_hash=$1 AND held)`, h).Scan(&applied, &held))
			require.Equal(t, 1, applied, "applied exactly once")
			require.Equal(t, 1, held)
			require.EqualValues(t, 1, observer.seen.Load(), "the follow-up runs once")
			require.Equal(t, "completed", frRead(t, p).State)
			require.ErrorIs(t, flaky.Finish(testContext, l, j, frExcluded(j), true), ErrStale)
		})
	}
}

func TestFinishRetriesOnlyTransientFailures(t *testing.T) {
	for _, code := range []string{"55P03", "57014", "57P01", "40001", "40P01", "53300", "08006", "25P04"} {
		require.True(t, finishRetryable(&pgconn.PgError{Code: code}, false), code)
	}
	for _, code := range []string{"23514", "22P05", "42P01"} {
		require.False(t, finishRetryable(&pgconn.PgError{Code: code}, true), code)
	}
	require.True(t, finishRetryable(context.DeadlineExceeded, false))
	require.True(t, finishRetryable(io.ErrUnexpectedEOF, false))
	require.True(t, finishRetryable(net.ErrClosed, false))
	require.True(t, finishRetryable(&net.OpError{Op: "read", Err: syscall.ECONNRESET}, false))
	require.True(t, finishRetryable(errors.New("unknown commit result"), true))
	require.False(t, finishRetryable(errors.New("pipeline_result_limit"), false))
	require.False(t, finishRetryable(ErrStale, false))
	require.False(t, finishRetryable(pgx.ErrNoRows, false))
}

// Connections that fail at once must not turn the retry window into a busy loop.
func TestFinishPausesBetweenInstantFailures(t *testing.T) {
	s, _, _, _ := frSetup(t)
	l, j := frAnswered(t, s)
	s.pool = lazy.New(func() (*pgxpool.Pool, error) { return nil, io.ErrUnexpectedEOF })
	l.deadline = time.Now().Add(finishReserve + 2*time.Second)
	require.ErrorIs(t, s.Finish(testContext, l, j, policyResult(j), true), io.ErrUnexpectedEOF)
	require.Equal(t, 2.0, frEvents(s, "retried"))
	require.Equal(t, 1.0, frEvents(s, "unsaved"))
}
