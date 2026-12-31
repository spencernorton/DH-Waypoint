package processors

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFinishLetsSlowReviewUseRetryWindow(t *testing.T) {
	s, p, svc, _ := frSetup(t)
	// A complete review of a large file list can take longer than the
	// ordinary transaction budget on every attempt, even without a lock wait.
	_, err := p.Exec(testContext, `CREATE FUNCTION synthetic_slow_review() RETURNS trigger
    LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(2.15); RETURN NEW; END $$;
    CREATE TRIGGER synthetic_slow_review BEFORE INSERT ON processor_publication_reviews
    FOR EACH ROW EXECUTE FUNCTION synthetic_slow_review();`)
	require.NoError(t, err)
	_, err = s.RunOne(testContext)
	require.NoError(t, err)
	x := frRead(t, p)
	require.Equal(t, "completed", x.State)
	require.Positive(t, frEvents(s, "retried"))
	require.Equal(t, []int{1, 1, 1, 1}, []int{x.Attempts, x.AttemptRows, x.Applied, x.Approved})
	require.EqualValues(t, 1, svc.calls.Load())
}
