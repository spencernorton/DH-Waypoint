package processors

import (
	"cmp"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/stretchr/testify/require"
)

func pacingStore(t *testing.T, workers int) *Store {
	t.Helper()
	c := NewDefaultConfig()
	c.ScanBatch, c.Concurrency = 64, workers
	s, err := NewStore(c, lazy.New(func() (*pgxpool.Pool, error) { return nil, errors.New("no database") }), "synthetic-core-v1")
	require.NoError(t, err)
	return s
}

func TestScanLoopFollowsBacklogButStaysIdleWithoutIt(t *testing.T) {
	const window = 10*time.Second + time.Millisecond
	for _, tc := range []struct {
		name     string
		admitted int
		report   scanReport
		err      error
		hungry   bool
		workers  int
		scans    int
	}{
		{name: "idle", scans: 11},
		{name: "a few new torrents", admitted: 3, report: scanReport{open: 3}, scans: 11},
		{name: "work that cannot be queued", report: scanReport{more: true}, scans: 11},
		{name: "backlog and a short queue", admitted: 64, report: scanReport{more: true, open: 100}, scans: 201},
		{name: "the control row stays free as long as it was held", admitted: 64, report: scanReport{more: true, open: 100, held: 150 * time.Millisecond}, scans: 67},
		{name: "a slow scan does not stop the pace", admitted: 64, report: scanReport{more: true, open: 100, held: time.Minute}, scans: 11},
		{name: "backlog and a long queue", admitted: 64, report: scanReport{more: true, open: 128}, scans: 11},
		{name: "backlog and a queue just emptied", admitted: 64, report: scanReport{more: true, open: 128}, hungry: true, scans: 201},
		{name: "a queue that is long for two workers", admitted: 64, report: scanReport{more: true, open: 64}, workers: 2, scans: 11},
		{name: "two workers that emptied it", admitted: 64, report: scanReport{more: true, open: 64}, workers: 2, hungry: true, scans: 201},
		{name: "backlog and many retries", admitted: 64, report: scanReport{more: true, open: 256}, hungry: true, scans: 11},
		{name: "an outage", admitted: 64, report: scanReport{more: true}, err: errors.New("synthetic"), scans: 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := pacingStore(t, cmp.Or(tc.workers, 32))
				ctx, cancel := context.WithTimeout(t.Context(), window)
				defer cancel()
				scans := 0
				if tc.hungry {
					go func() {
						for ctx.Err() == nil {
							select {
							case s.hungry <- struct{}{}:
							case <-ctx.Done():
							}
						}
					}()
				}
				s.scanLoop(ctx, func(_ context.Context, r *scanReport) (int, error) {
					scans++
					*r = tc.report
					return tc.admitted, tc.err
				})
				require.Equal(t, tc.scans, scans)
			})
		})
	}
}

func TestStepLoopWakesForNewJobsButNotAfterAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := pacingStore(t, 4)
		ctx, cancel := context.WithCancel(t.Context())
		var jobs, steps atomic.Int32
		var fail atomic.Bool
		go s.stepLoop(ctx, func(context.Context) (bool, error) {
			if fail.Load() {
				steps.Add(1)
				return true, errors.New("synthetic")
			}
			if jobs.Load() == 0 {
				return false, nil
			}
			jobs.Add(-1)
			steps.Add(1)
			return true, nil
		})
		synctest.Wait()
		require.Len(t, s.hungry, 1, "an idle worker says so")
		jobs.Store(3)
		s.wakeWorkers(3)
		synctest.Wait()
		require.EqualValues(t, 3, steps.Load(), "new jobs do not wait for the tick")

		fail.Store(true)
		for len(s.wake) > 0 {
			<-s.wake
		}
		time.Sleep(time.Second)
		synctest.Wait()
		require.EqualValues(t, 4, steps.Load())
		s.wakeWorkers(100)
		synctest.Wait()
		require.EqualValues(t, 4, steps.Load(), "failing work keeps one attempt per tick")
		time.Sleep(time.Second)
		synctest.Wait()
		require.EqualValues(t, 5, steps.Load())
		cancel()
		synctest.Wait()
	})
}
