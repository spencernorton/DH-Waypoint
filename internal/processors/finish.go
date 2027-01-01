package processors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
)

const (
	// finishAttemptTimeout is the initial transaction budget. After a local
	// timeout the worker may use the rest of finishWindow on its next try.
	finishAttemptTimeout = 2 * time.Second
	// finishLockTimeout bounds the wait for each source row lock. It ends a
	// blocked attempt with a server error, which releases the registry lock
	// and keeps the connection.
	finishLockTimeout = "1s"
	// finishWindow bounds how long a worker keeps retrying one result.
	finishWindow = 8 * time.Second
	// finishReserve is the end of the lease kept for saving the result.
	finishReserve     = 1500 * time.Millisecond
	finishSaveTimeout = time.Second
	finishPause       = 250 * time.Millisecond
	finishPauseMax    = time.Second
	finishDelay       = 5 * time.Second
	finishDelayMax    = time.Minute
)

// errFinishPending reports a result that was not applied: its job is deferred.
var errFinishPending = errors.New("finish_pending")

// pendingFinish is a validated result whose application was blocked. It is
// stored under the finish_pending key of prepared_job, next to the job it
// answers. A release without this code ignores the key and asks the service again.
type pendingFinish struct {
	Result v1.Result `json:"result"`
	Since  time.Time `json:"since"`
	Tries  int       `json:"tries"`
}

// finishCommit identifies one finishing transaction, so that a commit whose
// reply was lost can be looked up, and holds what to do once it is known to
// have committed.
type finishCommit struct {
	xid             string
	effects         *applyEffects
	policyExhausted string
}

// Finish is a compare-and-swap on the still-valid lease. Terminal results are
// applied once, or not at all; duplicate/late responses lose. A transient
// database failure is retried in new transactions while the lease lasts, each
// rechecking epoch, ownership and source. If the last step still cannot be
// applied, its result is saved and the job deferred: a later lease rechecks
// everything and applies it without asking the service again.
func (s *Store) Finish(ctx context.Context, l Lease, j v1.Job, r v1.Result, dispatched bool) error {
	if e := validateResult(r, j); e != nil {
		return e
	}
	deadline := time.Now().Add(finishWindow)
	if end := l.deadline.Add(-finishReserve); !l.deadline.IsZero() && end.Before(deadline) {
		deadline = end
	}
	var doubt *finishCommit
	limit := time.Now().Add(finishAttemptTimeout)
	// A saved answer has exhausted one finish window already. Let the
	// next transaction use its full bounded window in one attempt, still
	// subject to cancellation, the lock timeout and the lease reserve.
	if l.pending != nil && !dispatched {
		limit = deadline
	}
	for pause := finishPause; ; pause = min(2*pause, finishPauseMax) {
		bounded, cancel := context.WithDeadline(ctx, limit)
		commit, err := s.finishOnce(bounded, l, j, r, dispatched, doubt)
		timedOut := errors.Is(bounded.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil {
			s.finished(ctx, l, commit, commit == doubt)
			return nil
		}
		if commit != nil {
			doubt = commit
		}
		if !finishRetryable(err, commit != nil) {
			return err
		}
		if ctx.Err() == nil && time.Until(deadline) >= pause+finishPause {
			s.metrics.finishes.WithLabelValues("retried").Inc()
			select {
			case <-ctx.Done():
			case <-time.After(pause):
				// Repeating a fixed two-second deadline can starve a large
				// release forever. The next attempt still takes fresh locks
				// and rechecks authority. Leave the lock timeout and the
				// original lease reserve and total retry window intact.
				if limit = time.Now().Add(finishAttemptTimeout); timedOut || limit.After(deadline) {
					limit = deadline
				}
				continue
			}
		}
		return s.saveFinish(ctx, l, r, dispatched, doubt, err)
	}
}

// finished runs what must follow a commit exactly once.
func (s *Store) finished(ctx context.Context, l Lease, c *finishCommit, confirmed bool) {
	if confirmed {
		s.metrics.finishes.WithLabelValues("confirmed").Inc()
	}
	if l.pending != nil {
		s.metrics.finishes.WithLabelValues("recovered").Inc()
	}
	if c.policyExhausted != "" {
		s.metrics.policyExhausted.WithLabelValues(c.policyExhausted).Inc()
	}
	s.observeApplication(ctx, c.effects)
}

// lockFinish takes the registry lock and then the job lock, the order used
// everywhere, and checks that the lease and epoch still hold. A true landed
// means that the transaction in doubt did commit. The transaction status is read
// after the job lock, by which time the earlier transaction has ended.
func lockFinish(ctx context.Context, tx pgx.Tx, l Lease, doubt *finishCommit) (xid string, landed bool, err error) {
	var epoch int64
	if err = tx.QueryRow(ctx, `SELECT epoch,pg_current_xact_id()::text FROM processor_control WHERE singleton FOR KEY SHARE`).Scan(&epoch, &xid); err != nil {
		return "", false, err
	}
	var valid bool
	err = tx.QueryRow(ctx, `SELECT state='leased' AND lease_generation=$2 AND lease_until>clock_timestamp() FROM processor_jobs WHERE job_id=$1 FOR UPDATE`, l.ID, l.Generation).Scan(&valid)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", false, err
	}
	if doubt != nil {
		var committed bool
		if e := tx.QueryRow(ctx, `SELECT COALESCE(pg_xact_status($1::text::xid8)='committed',false)`, doubt.xid).Scan(&committed); e != nil {
			return "", false, e
		}
		if committed {
			return xid, true, nil
		}
	}
	if err != nil {
		return "", false, err
	}
	if !valid || epoch != l.Epoch {
		return "", false, ErrStale
	}
	return xid, false, nil
}

// saveFinish gives the lease back when the result could not be applied. It
// takes no source lock, so whoever holds the torrent cannot block it, and it
// grants nothing. Only a result that was about to be applied is saved; one
// that schedules another service attempt has nothing to keep. A job whose
// result stays blocked for the whole retry window fails without application.
func (s *Store) saveFinish(ctx context.Context, l Lease, r v1.Result, dispatched bool, doubt *finishCommit, cause error) error {
	retry, _, expired := s.retryStep(l, r, dispatched)
	// A canceled worker also cancels its request; that failure is not the
	// service's result.
	canceled := ctx.Err() != nil && r.Outcome == v1.Failed
	if l.Step+1 != len(l.Plan.Steps) || retry || expired || canceled {
		s.metrics.finishes.WithLabelValues("unsaved").Inc()
		return cause
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishSaveTimeout)
	defer cancel()
	event, err := s.saveFinishTx(bounded, l, r, dispatched, doubt)
	switch {
	case errors.Is(err, ErrStale):
		return ErrStale
	case err != nil:
		s.metrics.finishes.WithLabelValues("unsaved").Inc()
		return errors.Join(cause, err)
	case event == "confirmed":
		s.finished(ctx, l, doubt, true)
		return nil
	}
	s.metrics.finishes.WithLabelValues(event).Inc()
	if event == "exhausted" {
		return fmt.Errorf("finish_retry_exhausted: %w", cause)
	}
	return fmt.Errorf("%w: %w", errFinishPending, cause)
}

func (s *Store) saveFinishTx(ctx context.Context, l Lease, r v1.Result, dispatched bool, doubt *finishCommit) (string, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return "", err
	}
	defer rollback(tx)
	_, landed, err := lockFinish(ctx, tx, l, doubt)
	if err != nil {
		return "", err
	}
	if landed {
		return "confirmed", nil
	}
	if dispatched {
		if err = recordAttempt(ctx, tx, l, r); err != nil {
			return "", err
		}
	}
	next := pendingFinish{Result: r, Since: time.Now().UTC()}
	if l.pending != nil {
		next.Since, next.Tries = l.pending.Since, l.pending.Tries+1
		if time.Since(next.Since) >= s.retryWindow() {
			if _, err = tx.Exec(ctx, `UPDATE processor_jobs SET state='failed',outcome=$3,reason='finish_retry_exhausted',lease_until=NULL,finished_at=clock_timestamp(),prepared_job=prepared_job-'finish_pending' WHERE job_id=$1 AND lease_generation=$2`, l.ID, l.Generation, string(r.Outcome)); err != nil {
				return "", err
			}
			if _, err = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='failed',state_reason='finish_retry_exhausted',updated_at=clock_timestamp() WHERE result_job_id=$1 AND state='queued'`, l.ID); err != nil {
				return "", err
			}
			return "exhausted", tx.Commit(ctx)
		}
	}
	// A canonical CSAM exclusion is never stored (see
	// sanitizeReceiptsForStorage), and its sanitized form would lose the block.
	// That job, or one whose result does not fit, is reviewed again instead.
	var saved *string
	if r.Proposal == nil || r.Proposal.Exclusion == nil || !csamblocklist.IsCanonicalExclusionReason(r.Proposal.Exclusion.Reason) {
		raw, e := json.Marshal(map[string]pendingFinish{"finish_pending": next})
		if e != nil {
			return "", e
		}
		text := string(raw)
		saved = &text
	}
	// The service did answer, so the attempt is not counted against the step.
	// The job's age bounds this for results that have to be asked for again.
	refund := 0
	if dispatched && s.withinRetryWindow(l) {
		refund = 1
	}
	delay := min(finishDelay<<min(next.Tries, 8), finishDelayMax)
	if _, err = tx.Exec(ctx, `UPDATE processor_jobs SET state='deferred',outcome='',reason='finish_pending',lease_until=NULL,
 step_attempts=GREATEST(step_attempts-$3::int,0),available_at=clock_timestamp()+$4::interval,
 prepared_job=CASE WHEN octet_length((prepared_job||$5::jsonb)::text)<=262144 THEN prepared_job||$5::jsonb ELSE prepared_job-'finish_pending' END
 WHERE job_id=$1 AND lease_generation=$2`, l.ID, l.Generation, refund, delay.String(), saved); err != nil {
		return "", err
	}
	return "pending", tx.Commit(ctx)
}

// finishRetryable accepts only failures that say nothing about the result:
// timeouts, lock waits, conflicts, shortages and lost connections. A failed
// commit that the server did not reject is always looked up again.
func finishRetryable(err error, committing bool) bool {
	if errors.Is(err, ErrStale) || errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "55P03", "25P03", "25P04":
			return true
		}
		for _, class := range []string{"08", "40", "53", "57"} {
			if strings.HasPrefix(pgErr.Code, class) {
				return true
			}
		}
		return false
	}
	// Every network error has these methods, whether or not it is a timeout.
	var netErr interface {
		error
		Timeout() bool
		Temporary() bool
	}
	var connectErr *pgconn.ConnectError
	return committing || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.As(err, &netErr) || errors.As(err, &connectErr) || pgconn.SafeToRetry(err)
}
