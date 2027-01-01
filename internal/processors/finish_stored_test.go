package processors

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStoredFinishHasOneUnsplitAttempt(t *testing.T) {
	s, pool, service, hash := frSetup(t)
	s.cfg.RequestTimeout = 10 * time.Second
	holder := lwHold(t, pool)
	lwLock(t, holder, frParentLock, hash)
	lease, job := frAnswered(t, s)
	require.ErrorIs(t, s.Finish(testContext, frShort(lease), job, policyResult(job), true), errFinishPending)
	rollback(holder)
	require.True(t, frRead(t, pool).Saved)
	require.Zero(t, frRead(t, pool).Approved)
	// This takes less than a fresh finish window but more than either
	// side of an initial attempt followed by its remaining budget.
	_, err := pool.Exec(testContext, `CREATE FUNCTION synthetic_saved_review() RETURNS trigger
    LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(6.3); RETURN NEW; END $$;
    CREATE TRIGGER synthetic_saved_review BEFORE INSERT ON processor_publication_reviews
    FOR EACH ROW EXECUTE FUNCTION synthetic_saved_review();`)
	require.NoError(t, err)
	frDue(t, pool)
	_, err = s.RunOne(testContext)
	require.NoError(t, err)
	x := frRead(t, pool)
	require.Equal(t, "completed", x.State)
	require.Equal(t, []int{1, 1, 1, 1}, []int{x.Attempts, x.AttemptRows, x.Applied, x.Approved})
	require.Zero(t, service.calls.Load())
	require.Equal(t, 1.0, frEvents(s, "recovered"))
}
