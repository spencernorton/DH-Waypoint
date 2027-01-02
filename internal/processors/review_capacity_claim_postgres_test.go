package processors

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

// rcJobs stores jobs of every state, many of them with equal times, some not
// due and some of another epoch. It returns the hints that a worker could hold.
func rcJobs(t *testing.T, p *pgxpool.Pool, r *rand.Rand) []string {
	t.Helper()
	_, err := p.Exec(testContext, `DELETE FROM processor_jobs`)
	require.NoError(t, err)
	var hints []string
	for i := range 40 {
		id := fmt.Sprintf("%064x", r.Uint64())
		state := []string{"queued", "queued", "queued", "deferred", "deferred", "completed", "failed"}[r.IntN(7)]
		due, created, epoch := -time.Duration(r.IntN(6))*time.Minute-time.Minute, -time.Duration(r.IntN(3))*time.Hour, 0
		switch r.IntN(8) {
		case 0:
			due = time.Hour
		case 1:
			epoch = 1
		}
		_, err = p.Exec(testContext, `INSERT INTO processor_jobs
 (job_id,info_hash,input_revision,pipeline_revision,epoch,input,source,plan,state,lease_generation,step_attempts,created_at,available_at,prepared_job)
 SELECT $1,decode(lpad($2::text,40,'0'),'hex'),repeat('a',64),repeat('b',64),epoch+$3,'{}','{}','{}',$4,$5,$6,date_trunc('day',now())+$7::interval,date_trunc('minute',now())+$8::interval,
 CASE WHEN $5=3 THEN '{"finish_pending":{"since":"2026-01-01T00:00:00Z","tries":2,"result":{}}}'::jsonb END
 FROM processor_control WHERE singleton`, id, i, epoch, state, r.IntN(4), r.IntN(3), created.String(), due.String())
		require.NoError(t, err)
		if r.IntN(3) == 0 {
			hints = append(hints, id)
		}
	}
	return hints
}

// rcOneByOne leases jobs as each claim once did by itself.
func rcOneByOne(ctx context.Context, s *Store, tx pgx.Tx, epoch int64, limit int, order turns) ([]*Lease, turns, error) {
	var leases []*Lease
	for len(leases) < limit {
		l, err := s.claimNext(ctx, tx, epoch, order)
		if errors.Is(err, pgx.ErrNoRows) {
			order.mapped = nil
			break
		}
		if err != nil {
			return nil, order, err
		}
		leases = append(leases, l)
		if s.cfg.PreferMappedMedia {
			order.claimed(l.ID)
		}
	}
	return leases, order, nil
}

// Choosing jobs together leases the same jobs in the same order and leaves the
// same turns as choosing them one by one, also next to jobs that are locked.
func TestPostgresReviewClaimsChooseTheSameJobsTogether(t *testing.T) {
	s, p, _ := fixture(t)
	var epoch int64
	require.NoError(t, p.QueryRow(testContext, `SELECT epoch FROM processor_control WHERE singleton`).Scan(&epoch))
	r := rand.New(rand.NewPCG(7, 10))
	type view struct {
		ID               string
		Generation       int64
		StepAttempts     int
		Available        time.Time
		Saved            bool
		HasLocalDeadline bool
	}
	leased, blocked := 0, 0
	for round := range 120 {
		hints := rcJobs(t, p, r)
		s.cfg.PreferMappedMedia = round%4 != 0
		limit := 1 + r.IntN(maxClaims)
		held, err := p.Begin(testContext)
		require.NoError(t, err)
		if round%3 == 0 {
			// Another transaction holds some jobs, perhaps the oldest ones.
			tag, err := held.Exec(testContext, `SELECT 1 FROM processor_jobs WHERE state IN('queued','deferred') ORDER BY available_at,created_at,job_id OFFSET $1 LIMIT 2 FOR UPDATE`, r.IntN(4))
			require.NoError(t, err)
			blocked += int(tag.RowsAffected())
		}
		start := turns{mappedTurn: r.IntN(2) == 0, mapped: hints}
		type outcome struct {
			leases []view
			rows   []string
			next   turns
		}
		try := func(claim func(pgx.Tx, turns) ([]*Lease, turns, error)) (out outcome) {
			tx, err := p.Begin(testContext)
			require.NoError(t, err)
			defer rollback(tx)
			order := start
			order.mapped = append([]string(nil), start.mapped...)
			leases, next, err := claim(tx, order)
			require.NoError(t, err)
			for _, l := range leases {
				out.leases = append(out.leases, view{l.ID, l.Generation, l.StepAttempts, l.AvailableAt, l.pending != nil, !l.deadline.IsZero()})
			}
			rows, err := tx.Query(testContext, `SELECT concat_ws('|',job_id,state,lease_generation,step_attempts,attempts,available_at,lease_until IS NOT NULL,prepared_job) FROM processor_jobs ORDER BY job_id`)
			require.NoError(t, err)
			out.rows, err = pgx.CollectRows(rows, pgx.RowTo[string])
			require.NoError(t, err)
			out.next = next
			if len(next.mapped) == 0 {
				out.next.mapped = nil
			}
			return out
		}
		want := try(func(tx pgx.Tx, order turns) ([]*Lease, turns, error) {
			return rcOneByOne(testContext, s, tx, epoch, limit, order)
		})
		got := try(func(tx pgx.Tx, order turns) ([]*Lease, turns, error) {
			return s.claimDue(testContext, tx, epoch, limit, func() int { return limit }, order)
		})
		require.Equal(t, want, got, "round %d, up to %d jobs, hints %d", round, limit, len(hints))
		leased += len(got.leases)
		rollback(held)
	}
	require.Greater(t, leased, 300)
	require.Positive(t, blocked)
}

// Waiters that give up between the choice and the lease get no job.
func TestPostgresReviewClaimsLeaseOnlyForLiveWaiters(t *testing.T) {
	s, p, _ := fixture(t)
	s.cfg.PreferMappedMedia = false
	seedDispatchJobs(t, p)
	var epoch int64
	require.NoError(t, p.QueryRow(testContext, `SELECT epoch FROM processor_control WHERE singleton`).Scan(&epoch))
	for _, live := range []int{0, 2} {
		tx, err := p.Begin(testContext)
		require.NoError(t, err)
		order := turns{mapped: []string{"kept"}}
		leases, next, err := s.claimDue(testContext, tx, epoch, 6, func() int { return live }, order)
		require.NoError(t, err)
		require.Len(t, leases, live)
		require.Equal(t, order.mapped, next.mapped, "unused hints stay")
		var n int
		require.NoError(t, tx.QueryRow(testContext, `SELECT count(*) FROM processor_jobs WHERE state='leased'`).Scan(&n))
		require.Equal(t, live, n)
		rollback(tx)
	}
}

// Every lease of every process counts against the capacity, and one that ended
// is found wherever it is stored.
func TestPostgresReviewCapacityCountsAllLeases(t *testing.T) {
	s, p, _ := fixture(t)
	seedDispatchJobs(t, p)
	s.cfg.Concurrency = 3
	capacity := func() (int, bool) {
		t.Helper()
		tx, err := p.Begin(testContext)
		require.NoError(t, err)
		defer rollback(tx)
		busy, expired, err := s.leaseCapacity(testContext, tx)
		require.NoError(t, err)
		return busy, expired
	}
	for _, projected := range []bool{true, false} {
		s.dispatch.leaseProjection = projected
		busy, expired := capacity()
		require.Zero(t, busy)
		require.False(t, expired)
	}
	_, err := p.Exec(testContext, `UPDATE processor_jobs SET state='leased',lease_until=now()+right(job_id,2)::int*interval '1 minute' WHERE job_id<=lpad('5',64,'0')`)
	require.NoError(t, err)
	l, err := s.Claim(testContext)
	require.NoError(t, err)
	require.Nil(t, l, "another process with a higher limit uses more than this one may")
	_, err = p.Exec(testContext, `UPDATE processor_jobs SET lease_until=now()-interval '1 second' WHERE job_id=lpad('4',64,'0')`)
	require.NoError(t, err)
	for _, projected := range []bool{true, false} {
		s.dispatch.leaseProjection = projected
		busy, expired := capacity()
		require.Equal(t, 5, busy)
		require.True(t, expired)
	}
}

// An attempt starts only under the worker's own lease that still lasts.
func TestPostgresReviewAttemptNeedsTheCurrentLease(t *testing.T) {
	s, p, _ := fixture(t)
	register(t, s, newService(t, "synthetic-reviewer", []v1.Stage{v1.Classify}, nil))
	seedTorrent(t, p, 1, "movie")
	_, err := s.Scan(testContext)
	require.NoError(t, err)
	l, err := s.Claim(testContext)
	require.NoError(t, err)
	require.NotNil(t, l)
	attempts := func() (n int) {
		t.Helper()
		require.NoError(t, p.QueryRow(testContext, `SELECT attempts+step_attempts+(SELECT count(*) FROM processor_attempts) FROM processor_jobs WHERE job_id=$1`, l.ID).Scan(&n))
		return n
	}
	for name, sql := range map[string]string{
		"queued again": `UPDATE processor_jobs SET state='queued',lease_until=NULL WHERE job_id=$1`,
		"expired":      `UPDATE processor_jobs SET state='leased',lease_until=now()-interval '1 second' WHERE job_id=$1`,
		"failed":       `UPDATE processor_jobs SET state='failed',lease_until=NULL WHERE job_id=$1`,
	} {
		_, err = p.Exec(testContext, sql, l.ID)
		require.NoError(t, err)
		require.ErrorIs(t, s.startAttempt(testContext, *l), ErrStale, name)
	}
	_, err = p.Exec(testContext, `UPDATE processor_jobs SET state='leased',lease_until=now()+interval '1 minute' WHERE job_id=$1`, l.ID)
	require.NoError(t, err)
	other := *l
	other.Generation++
	require.ErrorIs(t, s.startAttempt(testContext, other), ErrStale)
	require.Zero(t, attempts())
	require.NoError(t, s.startAttempt(testContext, *l))
	require.Equal(t, 3, attempts())
}

// A long catalogue read keeps every dead row version. Leasing and starting a
// known job must still go through its key. With state='leased' as a plain
// condition, the start reads the index entries of all earlier leases instead.
func TestPostgresReviewReadsStayBoundedUnderALongSnapshot(t *testing.T) {
	s, p, _ := fixture(t)
	s.cfg.Concurrency = 32
	pin, err := p.BeginTx(testContext, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	require.NoError(t, err)
	defer rollback(pin)
	_, err = pin.Exec(testContext, `SELECT count(*) FROM processor_jobs`)
	require.NoError(t, err)
	const earlier = 3000
	rbChurn(t, p, earlier)
	_, err = p.Exec(testContext, `ANALYZE processor_jobs`)
	require.NoError(t, err)
	seedDispatchJobs(t, p)
	buffers := func(tx pgx.Tx, sql string, args ...any) (plan string, n int) {
		t.Helper()
		rows, err := tx.Query(testContext, `EXPLAIN (ANALYZE,BUFFERS,COSTS OFF,TIMING OFF) `+sql, append([]any{pgx.QueryExecModeCacheDescribe}, args...)...)
		require.NoError(t, err)
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		for _, line := range lines {
			if at := strings.Index(line, "Buffers: shared"); at >= 0 {
				for _, f := range strings.Fields(line[at:]) {
					var x int
					if _, err := fmt.Sscanf(f, "hit=%d", &x); err == nil {
						n += x
					} else if _, err := fmt.Sscanf(f, "read=%d", &x); err == nil {
						n += x
					}
				}
				break // the first line is the total
			}
		}
		return strings.Join(lines, "\n"), n
	}
	tx, err := p.Begin(testContext)
	require.NoError(t, err)
	defer rollback(tx)
	var epoch int64
	require.NoError(t, tx.QueryRow(testContext, `SELECT epoch FROM processor_control WHERE singleton`).Scan(&epoch))
	_, due := buffers(tx, dueJobsSQL, epoch, 8, []string{})
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = fmt.Sprintf("%064d", i+1)
	}
	plan, lease := buffers(tx, leaseJobsSQL, "15 seconds", epoch, ids)
	require.Less(t, lease, 1200, "eight jobs are leased through their keys:\n%s", plan)
	var leased int
	require.NoError(t, tx.QueryRow(testContext, `SELECT count(*) FROM processor_jobs
 WHERE job_id=ANY($1) AND state='leased' AND lease_generation=1`, ids).Scan(&leased))
	require.Equal(t, len(ids), leased)
	plan, start := buffers(tx, startAttemptSQL, ids[0], 1)
	var started int
	require.NoError(t, tx.QueryRow(testContext, "SELECT attempts FROM processor_jobs WHERE job_id=$1", ids[0]).Scan(&started))
	require.Equal(t, 1, started)
	require.Less(t, start, 100, "one job is read through its key:\n%s", plan)
	t.Logf("after %d earlier jobs: choosing up to 8 jobs read %d buffers, leasing them %d, starting one %d", earlier, due, lease, start)
}

// A cancellation between the shared due read and the claim must still take
// effect. Starting with zero waiters would only test the serial path.
func TestPostgresReviewClaimsShrinkingBatch(t *testing.T) {
	s, p, _ := fixture(t)
	s.cfg.PreferMappedMedia = false
	seedDispatchJobs(t, p)
	var epoch int64
	require.NoError(t, p.QueryRow(testContext, "SELECT epoch FROM processor_control WHERE singleton").Scan(&epoch))
	for _, remaining := range []int{0, 1, 3} {
		t.Run(fmt.Sprint(remaining), func(t *testing.T) {
			tx, err := p.Begin(testContext)
			require.NoError(t, err)
			defer rollback(tx)
			reads := 0
			active := func() int {
				reads++
				if reads == 1 {
					return 6
				}
				return remaining
			}
			order := turns{mapped: []string{"kept"}}
			got, next, e := s.claimDue(testContext, tx, epoch, 6, active, order)
			require.NoError(t, e)
			require.GreaterOrEqual(t, reads, 2)
			require.Len(t, got, remaining)
			require.Equal(t, order.mapped, next.mapped)
			for i, x := range got {
				require.Equal(t, fmt.Sprintf("%064d", i+1), x.ID)
			}
			var leased int
			require.NoError(t, tx.QueryRow(testContext, "SELECT count(*) FROM processor_jobs WHERE state='leased'").Scan(&leased))
			require.Equal(t, remaining, leased)
		})
	}
}

// A member of a chosen batch finished before the UPDATE. No other selected
// job may have advanced its lease generation until the choice is retried.
func TestPostgresReviewClaimsCompletedMember(t *testing.T) {
	s, p, _ := fixture(t)
	seedDispatchJobs(t, p)
	var epoch int64
	require.NoError(t, p.QueryRow(testContext, "SELECT epoch FROM processor_control WHERE singleton").Scan(&epoch))
	tx, err := p.Begin(testContext)
	require.NoError(t, err)
	defer rollback(tx)
	ids := []string{fmt.Sprintf("%064d", 1), fmt.Sprintf("%064d", 2), fmt.Sprintf("%064d", 3)}
	result, err := p.Exec(testContext, `UPDATE processor_jobs SET state='completed', finished_at=clock_timestamp() WHERE job_id=$1`, ids[1])
	require.NoError(t, err)
	require.EqualValues(t, 1, result.RowsAffected())
	got, err := s.leaseJobs(testContext, tx, epoch, ids)
	require.NoError(t, err)
	require.Empty(t, got)
	var untouched, completed int
	require.NoError(t, tx.QueryRow(testContext, `SELECT count(*) FILTER(WHERE state='queued' AND lease_generation=0 AND lease_until IS NULL), count(*) FILTER(WHERE state='completed' AND lease_generation=0) FROM processor_jobs WHERE job_id=ANY($1)`, ids).Scan(&untouched, &completed))
	require.Equal(t, 2, untouched)
	require.Equal(t, 1, completed)
	retry, err := s.leaseJobs(testContext, tx, epoch, []string{ids[0], ids[2]})
	require.NoError(t, err)
	require.Len(t, retry, 2)
	require.Equal(t, ids[0], retry[0].ID)
	require.Equal(t, ids[2], retry[1].ID)
}
