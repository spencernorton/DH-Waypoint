package processors

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

// ccCommitHookConn triggers onCommit once when a PostgreSQL COMMIT message is
// sent over the wire, allowing deterministic cancellation during tx.Commit
// under context.WithoutCancel.
type ccCommitHookConn struct {
	net.Conn
	armed    *atomic.Bool
	onCommit func()
}

func (c *ccCommitHookConn) Write(b []byte) (int, error) {
	if bytes.Contains(bytes.ToLower(b), []byte("commit")) && c.armed.CompareAndSwap(true, false) {
		c.onCommit()
	}
	return c.Conn.Write(b)
}

func ccHookedStore(t *testing.T, base *Store, p *pgxpool.Pool, armed *atomic.Bool, onCommit func()) *Store {
	t.Helper()
	cfg := p.Config().Copy()
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &ccCommitHookConn{Conn: conn, armed: armed, onCommit: onCommit}, nil
	}
	pool, err := pgxpool.NewWithConfig(testContext, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	st, err := NewStore(base.cfg, lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }), base.policy)
	require.NoError(t, err)
	require.NoError(t, st.SetPublicationConfig(base.publication))
	st.scanHold = time.Hour
	return st
}

func ccWaitForLock(t *testing.T, p *pgxpool.Pool, queryPrefix string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting bool
		err := p.QueryRow(testContext, `SELECT EXISTS(
 SELECT 1 FROM pg_stat_activity
 WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE $1
)`, queryPrefix+"%").Scan(&waiting)
		return err == nil && waiting
	}, 10*time.Second, 5*time.Millisecond)
}

func TestPostgresClaimCancellationSharedWaitersNeverReceiveLeaseOrPenalizeJob(t *testing.T) {
	t.Run("all_canceled_before_commit_rolls_back", func(t *testing.T) {
		s, p, _ := fixture(t)
		s.cfg.Concurrency = 4
		s.cfg.MaxAttempts = 1
		svc := newService(t, "synthetic-cancel-before-commit", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
			return result(j, "movie")
		})
		register(t, s, svc)
		for i := byte(1); i <= 3; i++ {
			seedTorrent(t, p, 100+i, nil)
		}
		require.Equal(t, 3, scanned(t, s))

		// Hold gate first so all 3 workers enqueue into waiting, then hold the
		// advisory lock so the leader takes all 3 into one shared claim batch
		// and pauses before commit.
		blocker, err := p.Begin(testContext)
		require.NoError(t, err)
		defer rollback(blocker)
		_, err = blocker.Exec(testContext, `SELECT pg_advisory_xact_lock('processor_jobs'::regclass::oid::int, 1)`)
		require.NoError(t, err)

		s.dispatch.gate <- struct{}{}
		ctx, cancel := context.WithCancel(testContext)
		defer cancel()
		type outcome struct {
			worked bool
			err    error
		}
		results := make(chan outcome, 3)
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				worked, runErr := s.RunOne(ctx)
				results <- outcome{worked: worked, err: runErr}
			})
		}
		require.Eventually(t, func() bool {
			s.dispatch.mu.Lock()
			defer s.dispatch.mu.Unlock()
			return len(s.dispatch.waiting) == 3
		}, 5*time.Second, 5*time.Millisecond)
		<-s.dispatch.gate
		ccWaitForLock(t, p, `SELECT pg_advisory_xact_lock`)

		cancel()
		require.NoError(t, blocker.Rollback(testContext))
		wg.Wait()
		close(results)
		for r := range results {
			require.False(t, r.worked)
			require.ErrorIs(t, r.err, context.Canceled)
		}

		var queued, leased, activeLeases, prepFailures, attempts, maxGen int
		require.NoError(t, p.QueryRow(testContext, `SELECT
 count(*) FILTER(WHERE state='queued'),
 count(*) FILTER(WHERE state='leased'),
 (SELECT count(*) FROM processor_active_leases),
 COALESCE(sum(preparation_failures),0),
 COALESCE(sum(attempts),0),
 COALESCE(max(lease_generation),0)
 FROM processor_jobs`).Scan(&queued, &leased, &activeLeases, &prepFailures, &attempts, &maxGen))
		require.Equal(t, 3, queued)
		require.Zero(t, leased)
		require.Zero(t, activeLeases)
		require.Zero(t, prepFailures)
		require.Zero(t, attempts)
		require.Zero(t, maxGen)
		require.Zero(t, svc.calls.Load())
	})

	t.Run("all_canceled_during_commit_requeues_all_shared_leases", func(t *testing.T) {
		s, p, _ := fixture(t)
		s.cfg.Concurrency = 4
		s.cfg.MaxAttempts = 1
		svc := newService(t, "synthetic-cancel-during-commit", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
			return result(j, "movie")
		})
		register(t, s, svc)
		for i := byte(1); i <= 3; i++ {
			seedTorrent(t, p, 110+i, nil)
		}
		require.Equal(t, 3, scanned(t, s))

		ctx, cancel := context.WithCancel(testContext)
		defer cancel()
		var armed atomic.Bool
		hooked := ccHookedStore(t, s, p, &armed, cancel)

		// Hold gate so all 3 workers coalesce into a single shared claim batch,
		// then arm the commit hook right before releasing gate.
		hooked.dispatch.gate <- struct{}{}
		type outcome struct {
			worked bool
			err    error
		}
		results := make(chan outcome, 3)
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				worked, runErr := hooked.RunOne(ctx)
				results <- outcome{worked: worked, err: runErr}
			})
		}
		require.Eventually(t, func() bool {
			hooked.dispatch.mu.Lock()
			defer hooked.dispatch.mu.Unlock()
			return len(hooked.dispatch.waiting) == 3
		}, 5*time.Second, 5*time.Millisecond)

		armed.Store(true)
		<-hooked.dispatch.gate
		wg.Wait()
		close(results)

		require.False(t, armed.Load(), "commit hook must have fired during shared claim commit")
		for r := range results {
			require.False(t, r.worked)
			require.ErrorIs(t, r.err, context.Canceled)
		}

		var queued, leased, failed, activeLeases, prepFailures, attempts, attemptRows int
		require.NoError(t, p.QueryRow(testContext, `SELECT
 count(*) FILTER(WHERE state='queued' AND lease_until IS NULL),
 count(*) FILTER(WHERE state='leased'),
 count(*) FILTER(WHERE state='failed'),
 (SELECT count(*) FROM processor_active_leases),
 COALESCE(sum(preparation_failures),0),
 COALESCE(sum(attempts),0),
 (SELECT count(*) FROM processor_attempts)
 FROM processor_jobs`).Scan(&queued, &leased, &failed, &activeLeases, &prepFailures, &attempts, &attemptRows))
		require.Equal(t, 3, queued)
		require.Zero(t, leased)
		require.Zero(t, failed)
		require.Zero(t, activeLeases)
		require.Zero(t, prepFailures)
		require.Zero(t, attempts)
		require.Zero(t, attemptRows)
		require.Zero(t, svc.calls.Load())

		// A healthy worker immediately claims and completes all 3 jobs.
		for range 3 {
			run(t, s)
		}
		var completed int
		require.NoError(t, p.QueryRow(testContext, `SELECT count(*) FROM processor_jobs WHERE state='completed' AND preparation_failures=0 AND attempts=1`).Scan(&completed))
		require.Equal(t, 3, completed)
	})

	t.Run("mixed_batch_keeps_live_lease_and_requeues_canceled_waiter_lease", func(t *testing.T) {
		s, p, _ := fixture(t)
		s.cfg.Concurrency = 4
		s.cfg.MaxAttempts = 1
		svc := newService(t, "synthetic-cancel-mixed", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
			return result(j, "movie")
		})
		register(t, s, svc)
		seedTorrent(t, p, 121, nil)
		seedTorrent(t, p, 122, nil)
		require.Equal(t, 2, scanned(t, s))

		waiterCtx, cancelWaiter := context.WithCancel(testContext)
		defer cancelWaiter()
		var armed atomic.Bool
		hooked := ccHookedStore(t, s, p, &armed, cancelWaiter)

		type claimRes struct {
			lease *Lease
			err   error
		}
		leaderCh := make(chan claimRes, 1)
		waiterCh := make(chan claimRes, 1)

		// Acquire gate manually, enqueue live leader + cancelable waiter,
		// arm the commit hook, and release gate so both share one claim commit.
		hooked.dispatch.gate <- struct{}{}
		go func() {
			l, err := hooked.Claim(testContext)
			leaderCh <- claimRes{lease: l, err: err}
		}()
		require.Eventually(t, func() bool {
			hooked.dispatch.mu.Lock()
			defer hooked.dispatch.mu.Unlock()
			return len(hooked.dispatch.waiting) == 1
		}, 5*time.Second, 5*time.Millisecond)
		go func() {
			l, err := hooked.Claim(waiterCtx)
			waiterCh <- claimRes{lease: l, err: err}
		}()
		require.Eventually(t, func() bool {
			hooked.dispatch.mu.Lock()
			defer hooked.dispatch.mu.Unlock()
			return len(hooked.dispatch.waiting) == 2
		}, 5*time.Second, 5*time.Millisecond)

		armed.Store(true)
		<-hooked.dispatch.gate

		leaderGot := <-leaderCh
		waiterGot := <-waiterCh
		require.False(t, armed.Load(), "commit hook must have fired during coalesced claim")
		require.NoError(t, leaderGot.err)
		require.NotNil(t, leaderGot.lease)
		require.Nil(t, waiterGot.lease)
		require.ErrorIs(t, waiterGot.err, context.Canceled)

		var queued, leased, activeLeases, prepFailures int
		require.NoError(t, p.QueryRow(testContext, `SELECT
 count(*) FILTER(WHERE state='queued' AND lease_until IS NULL),
 count(*) FILTER(WHERE state='leased'),
 (SELECT count(*) FROM processor_active_leases),
 COALESCE(sum(preparation_failures),0)
 FROM processor_jobs`).Scan(&queued, &leased, &activeLeases, &prepFailures))
		require.Equal(t, 1, queued, "unused lease for canceled waiter must be cleanly requeued")
		require.Equal(t, 1, leased, "live caller keeps its lease")
		require.Equal(t, 1, activeLeases)
		require.Zero(t, prepFailures)
	})
}

func TestPostgresRunOneCancellationDuringPrepareRequeuesWithoutPenalty(t *testing.T) {
	s, p, _ := fixture(t)
	s.cfg.MaxAttempts = 1
	s.cfg.RequestTimeout = 10 * time.Second
	svc := newService(t, "synthetic-cancel-prepare", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
		return result(j, "movie")
	})
	register(t, s, svc)
	seedTorrent(t, p, 130, nil)
	require.Equal(t, 1, scanned(t, s))

	lock, err := p.Begin(testContext)
	require.NoError(t, err)
	defer rollback(lock)
	_, err = lock.Exec(testContext, `LOCK TABLE torrents IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(testContext)
	done := make(chan error, 1)
	go func() {
		_, runErr := s.RunOne(ctx)
		done <- runErr
	}()
	ccWaitForLock(t, p, `SELECT jsonb_build_object`)

	cancel()
	runErr := <-done
	require.Error(t, runErr)
	require.NoError(t, lock.Rollback(testContext))

	var state, reason, outcome string
	var prepFailures, attempts, stepAttempts, activeLeases int
	require.NoError(t, p.QueryRow(testContext, `SELECT state,reason,outcome,preparation_failures,attempts,step_attempts,
 (SELECT count(*) FROM processor_active_leases) FROM processor_jobs`).
		Scan(&state, &reason, &outcome, &prepFailures, &attempts, &stepAttempts, &activeLeases))
	require.Equal(t, "queued", state)
	require.Empty(t, reason)
	require.Empty(t, outcome)
	require.Zero(t, prepFailures, "outer context cancellation must not charge preparation_failures")
	require.Zero(t, attempts)
	require.Zero(t, stepAttempts)
	require.Zero(t, activeLeases)
	require.Zero(t, svc.calls.Load())

	// Healthy worker immediately completes the requeued job.
	run(t, s)
	require.NoError(t, p.QueryRow(testContext, `SELECT state,preparation_failures,attempts FROM processor_jobs`).
		Scan(&state, &prepFailures, &attempts))
	require.Equal(t, "completed", state)
	require.Zero(t, prepFailures)
	require.Equal(t, 1, attempts)
	require.EqualValues(t, 1, svc.calls.Load())
}

func TestPostgresRunOneCancellationOuterDeadlineDuringPrepareRequeuesWithoutPenalty(t *testing.T) {
	s, p, _ := fixture(t)
	s.cfg.MaxAttempts = 1
	s.cfg.RequestTimeout = 10 * time.Second
	svc := newService(t, "synthetic-outer-deadline-prepare", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
		return result(j, "movie")
	})
	register(t, s, svc)
	seedTorrent(t, p, 132, nil)
	require.Equal(t, 1, scanned(t, s))

	lock, err := p.Begin(testContext)
	require.NoError(t, err)
	defer rollback(lock)
	_, err = lock.Exec(testContext, `LOCK TABLE torrents IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(testContext, 150*time.Millisecond)
	defer cancel()
	worked, runErr := s.RunOne(ctx)
	require.True(t, worked)
	require.ErrorIs(t, runErr, context.DeadlineExceeded)
	require.NoError(t, lock.Rollback(testContext))

	var state, reason, outcome string
	var prepFailures, attempts, activeLeases int
	require.NoError(t, p.QueryRow(testContext, `SELECT state,reason,outcome,preparation_failures,attempts,
 (SELECT count(*) FROM processor_active_leases) FROM processor_jobs`).
		Scan(&state, &reason, &outcome, &prepFailures, &attempts, &activeLeases))
	require.Equal(t, "queued", state)
	require.Empty(t, reason)
	require.Empty(t, outcome)
	require.Zero(t, prepFailures)
	require.Zero(t, attempts)
	require.Zero(t, activeLeases)
	require.Zero(t, svc.calls.Load())
}

func TestPostgresRunOneCancellationPreservesBoundedPreparationTimeoutPenalty(t *testing.T) {
	s, p, _ := fixture(t)
	s.cfg.MaxAttempts = 2
	s.cfg.RequestTimeout = 100 * time.Millisecond
	svc := newService(t, "synthetic-bounded-prep-timeout", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
		return result(j, "movie")
	})
	register(t, s, svc)
	seedTorrent(t, p, 131, nil)
	require.Equal(t, 1, scanned(t, s))

	lock, err := p.Begin(testContext)
	require.NoError(t, err)
	defer rollback(lock)
	_, err = lock.Exec(testContext, `LOCK TABLE torrents IN ACCESS EXCLUSIVE MODE`)
	require.NoError(t, err)

	// Outer context stays live; inner RequestTimeout expires in Prepare.
	worked, err := s.RunOne(testContext)
	require.True(t, worked)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, lock.Rollback(testContext))

	var state, reason, outcome string
	var prepFailures, attempts int
	require.NoError(t, p.QueryRow(testContext, `SELECT state,reason,outcome,preparation_failures,attempts FROM processor_jobs`).
		Scan(&state, &reason, &outcome, &prepFailures, &attempts))
	require.Equal(t, "deferred", state)
	require.Equal(t, "preparation_failed", reason)
	require.Equal(t, "failed", outcome)
	require.Equal(t, 1, prepFailures)
	require.Zero(t, attempts)
}

func TestPostgresClaimCancellationRespectsFenceAndGeneration(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(testContext)
	cancel()

	t.Run("operator_canceled", func(t *testing.T) {
		s, p, _ := fixture(t)
		register(t, s, newService(t, "synthetic-fence-cancel", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
			return result(j, "movie")
		}))
		seedTorrent(t, p, 140, nil)
		require.Equal(t, 1, scanned(t, s))
		lease, err := s.Claim(testContext)
		require.NoError(t, err)
		require.NotNil(t, lease)
		_, err = s.Cancel(testContext, lease.ID)
		require.NoError(t, err)

		require.ErrorIs(t, s.requeueUnusedLease(canceledCtx, *lease), ErrStale)
		var state string
		require.NoError(t, p.QueryRow(testContext, `SELECT state FROM processor_jobs WHERE job_id=$1`, lease.ID).Scan(&state))
		require.Equal(t, "canceled", state)
	})

	t.Run("epoch_changed", func(t *testing.T) {
		s, p, _ := fixture(t)
		entry := register(t, s, newService(t, "synthetic-fence-epoch", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
			return result(j, "movie")
		}))
		seedTorrent(t, p, 141, nil)
		require.Equal(t, 1, scanned(t, s))
		lease, err := s.Claim(testContext)
		require.NoError(t, err)
		require.NotNil(t, lease)
		paused := "paused"
		require.NoError(t, s.Control(testContext, entry.ID, v1.RegistryControl{
			ExpectedGeneration: entry.Generation,
			State:              &paused,
		}))

		require.ErrorIs(t, s.requeueUnusedLease(canceledCtx, *lease), ErrStale)
		var state string
		require.NoError(t, p.QueryRow(testContext, `SELECT state FROM processor_jobs WHERE job_id=$1`, lease.ID).Scan(&state))
		require.Equal(t, "stale", state)
	})

	t.Run("expired_and_reclaimed_generation", func(t *testing.T) {
		s, p, _ := fixture(t)
		register(t, s, newService(t, "synthetic-fence-gen", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
			return result(j, "movie")
		}))
		seedTorrent(t, p, 142, nil)
		require.Equal(t, 1, scanned(t, s))
		first, err := s.Claim(testContext)
		require.NoError(t, err)
		require.NotNil(t, first)
		_, err = p.Exec(testContext, `UPDATE processor_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE job_id=$1`, first.ID)
		require.NoError(t, err)
		second, err := s.Claim(testContext)
		require.NoError(t, err)
		require.NotNil(t, second)
		require.Greater(t, second.Generation, first.Generation)

		require.ErrorIs(t, s.requeueUnusedLease(canceledCtx, *first), ErrStale)
		var state string
		var gen int64
		require.NoError(t, p.QueryRow(testContext, `SELECT state,lease_generation FROM processor_jobs WHERE job_id=$1`, first.ID).Scan(&state, &gen))
		require.Equal(t, "leased", state)
		require.Equal(t, second.Generation, gen)
	})

	t.Run("attempt_already_started", func(t *testing.T) {
		s, p, _ := fixture(t)
		register(t, s, newService(t, "synthetic-fence-attempt", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
			return result(j, "movie")
		}))
		seedTorrent(t, p, 143, nil)
		require.Equal(t, 1, scanned(t, s))
		lease, err := s.Claim(testContext)
		require.NoError(t, err)
		require.NotNil(t, lease)
		_, err = s.Prepare(testContext, *lease)
		require.NoError(t, err)
		require.NoError(t, s.startAttempt(testContext, *lease))

		require.ErrorIs(t, s.requeueUnusedLease(canceledCtx, *lease), ErrStale)
		var state string
		var openAttempts int
		require.NoError(t, p.QueryRow(testContext, `SELECT state,(SELECT count(*) FROM processor_attempts WHERE job_id=$1 AND finished_at IS NULL) FROM processor_jobs WHERE job_id=$1`, lease.ID).Scan(&state, &openAttempts))
		require.Equal(t, "leased", state)
		require.Equal(t, 1, openAttempts)
	})
}

func TestPostgresRunOneCancellationPreservesFinishPending(t *testing.T) {
	t.Run("canceled_during_prepare", func(t *testing.T) {
		s, p, svc, h := frSetup(t)
		holder := lwHold(t, p)
		lwLock(t, holder, frParentLock, h)
		l, j := frAnswered(t, s)
		require.ErrorIs(t, s.Finish(testContext, frShort(l), j, policyResult(j), true), errFinishPending)
		rollback(holder)
		frDue(t, p)

		var beforeRaw []byte
		require.NoError(t, p.QueryRow(testContext, `SELECT prepared_job->'finish_pending' FROM processor_jobs WHERE job_id=$1`, l.ID).Scan(&beforeRaw))
		var before pendingFinish
		require.NoError(t, json.Unmarshal(beforeRaw, &before))
		require.Zero(t, before.Tries)

		// Block Prepare on torrents so RunOne claims the finish_pending lease and
		// then receives outer context cancellation during Prepare.
		lock, err := p.Begin(testContext)
		require.NoError(t, err)
		defer rollback(lock)
		_, err = lock.Exec(testContext, `LOCK TABLE torrents IN ACCESS EXCLUSIVE MODE`)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(testContext)
		done := make(chan error, 1)
		go func() {
			_, runErr := s.RunOne(ctx)
			done <- runErr
		}()
		ccWaitForLock(t, p, `SELECT jsonb_build_object`)

		cancel()
		require.Error(t, <-done)
		require.NoError(t, lock.Rollback(testContext))

		var state, reason, outcome string
		var prepFailures, attempts, stepAttempts, activeLeases int
		var afterRaw []byte
		require.NoError(t, p.QueryRow(testContext, `SELECT state,reason,outcome,preparation_failures,attempts,step_attempts,
 (SELECT count(*) FROM processor_active_leases),prepared_job->'finish_pending' FROM processor_jobs WHERE job_id=$1`, l.ID).
			Scan(&state, &reason, &outcome, &prepFailures, &attempts, &stepAttempts, &activeLeases, &afterRaw))
		require.Equal(t, "deferred", state)
		require.Equal(t, "finish_pending", reason)
		require.Empty(t, outcome)
		require.Zero(t, prepFailures)
		require.Equal(t, 1, attempts)
		require.Zero(t, stepAttempts)
		require.Zero(t, activeLeases)
		require.NotEmpty(t, afterRaw)
		var after pendingFinish
		require.NoError(t, json.Unmarshal(afterRaw, &after))
		require.True(t, before.Since.Equal(after.Since))
		require.Zero(t, after.Tries)

		// Healthy worker resumes finish_pending immediately without re-calling the service.
		run(t, s)
		x := frRead(t, p)
		require.Equal(t, "completed", x.State)
		require.Equal(t, "completed", x.Outcome)
		require.Equal(t, []int{1, 1, 1, 1}, []int{x.Attempts, x.AttemptRows, x.Applied, x.Approved})
		require.Zero(t, svc.calls.Load())
	})

	t.Run("canceled_during_claim_commit", func(t *testing.T) {
		s, p, svc, h := frSetup(t)
		holder := lwHold(t, p)
		lwLock(t, holder, frParentLock, h)
		l, j := frAnswered(t, s)
		require.ErrorIs(t, s.Finish(testContext, frShort(l), j, policyResult(j), true), errFinishPending)
		rollback(holder)
		frDue(t, p)

		ctx, cancel := context.WithCancel(testContext)
		defer cancel()
		var armed atomic.Bool
		hooked := ccHookedStore(t, s, p, &armed, cancel)
		armed.Store(true)
		got, err := hooked.Claim(ctx)
		require.False(t, armed.Load(), "commit hook must have fired")
		require.Nil(t, got)
		require.ErrorIs(t, err, context.Canceled)

		x := frRead(t, p)
		require.Equal(t, "deferred", x.State)
		require.Equal(t, "finish_pending", x.Reason)
		require.Empty(t, x.Outcome)
		require.True(t, x.Saved)
		require.Equal(t, 1, x.Attempts)
		require.Zero(t, x.StepAttempts)

		run(t, s)
		x = frRead(t, p)
		require.Equal(t, "completed", x.State)
		require.Equal(t, []int{1, 1, 1, 1}, []int{x.Attempts, x.AttemptRows, x.Applied, x.Approved})
		require.Zero(t, svc.calls.Load())
	})
}

func TestPostgresClaimCancellationStartAttemptBlockedRequeuesLease(t *testing.T) {
	s, p, _ := fixture(t)
	s.cfg.MaxAttempts = 1
	svc := newService(t, "synthetic-cancel-start-attempt", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result {
		return result(j, "movie")
	})
	register(t, s, svc)
	seedTorrent(t, p, 150, nil)
	require.Equal(t, 1, scanned(t, s))

	// Lock processor_attempts in SHARE ROW EXCLUSIVE mode so Prepare succeeds
	// and startAttempt blocks on INSERT INTO processor_attempts, while
	// requeueUnusedLease can still read processor_attempts to verify no attempt
	// was recorded.
	lock, err := p.Begin(testContext)
	require.NoError(t, err)
	defer rollback(lock)
	_, err = lock.Exec(testContext, `LOCK TABLE processor_attempts IN SHARE ROW EXCLUSIVE MODE`)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(testContext)
	done := make(chan error, 1)
	go func() {
		_, runErr := s.RunOne(ctx)
		done <- runErr
	}()
	ccWaitForLock(t, p, `INSERT INTO processor_attempts`)

	cancel()
	require.Error(t, <-done)
	require.NoError(t, lock.Rollback(testContext))

	var state string
	var prepFailures, attempts, attemptRows, activeLeases int
	require.NoError(t, p.QueryRow(testContext, `SELECT state,preparation_failures,attempts,
 (SELECT count(*) FROM processor_attempts),(SELECT count(*) FROM processor_active_leases)
 FROM processor_jobs`).Scan(&state, &prepFailures, &attempts, &attemptRows, &activeLeases))
	require.Equal(t, "queued", state)
	require.Zero(t, prepFailures)
	require.Zero(t, attempts)
	require.Zero(t, attemptRows)
	require.Zero(t, activeLeases)
	require.Zero(t, svc.calls.Load())

	run(t, s)
	require.NoError(t, p.QueryRow(testContext, `SELECT state,attempts FROM processor_jobs`).Scan(&state, &attempts))
	require.Equal(t, "completed", state)
	require.Equal(t, 1, attempts)
}

// Cancel the leader exactly while it removes this live follower from the queue.
type cancelLeaderOnCheck struct {
	context.Context
	cancel context.CancelFunc
}

func (c cancelLeaderOnCheck) Err() error {
	c.cancel()
	return c.Context.Err()
}
func TestPostgresLeaderCanceledDuringTakeMustAnswerFollowers(t *testing.T) {
	s, p, _ := fixture(t)
	s.cfg.Concurrency = 2
	svc := newService(t, "synthetic-cancel-take", []v1.Stage{v1.Classify}, func(j v1.Job) v1.Result { return result(j, "movie") })
	register(t, s, svc)
	seedTorrent(t, p, 121, nil)
	require.Equal(t, 1, scanned(t, s))
	ctx, cancel := context.WithCancel(testContext)
	defer cancel()
	other := s.dispatch.wait(cancelLeaderOnCheck{testContext, cancel})
	lease, err := s.Claim(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, lease)
	select {
	case got := <-other.ch:
		require.NoError(t, got.err)
		require.NotNil(t, got.lease)
	case <-time.After(time.Second):
		t.Fatal("the leader lost a live follower")
	}
}
