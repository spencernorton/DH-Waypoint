package processors

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/worker"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

// Worker never makes optional availability a core startup/readiness condition.
func (s *Store) Worker() worker.Worker {
	var cancel context.CancelFunc
	var wg sync.WaitGroup
	return worker.NewWorker("processors", fx.Hook{OnStart: func(context.Context) error {
		ctx, c := context.WithCancel(context.Background())
		cancel = c
		launch := func(interval time.Duration, f func(context.Context)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tick := time.NewTicker(interval)
				defer tick.Stop()
				for {
					f(ctx)
					select {
					case <-ctx.Done():
						return
					case <-tick.C:
					}
				}
			}()
		}
		wg.Go(func() { s.scanLoop(ctx, s.scan) })
		launch(pluginSyncInterval, func(ctx context.Context) {
			_ = s.Refresh(ctx)
			if err := s.SyncPluginDir(ctx); err != nil {
				s.log().Warnw("plugin directory sync", "error", err)
			}
			_ = s.Refresh(ctx)
			_, _ = s.DeliverFeedback(ctx)
			s.updateGauges(ctx)
		})
		for range s.cfg.Concurrency {
			wg.Go(func() { s.stepLoop(ctx, s.RunOne) })
		}
		return nil
	}, OnStop: func(ctx context.Context) error {
		if cancel == nil {
			return nil
		}
		cancel()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}})
}

// shortQueue is the number of open jobs below which scans hurry. A longer queue
// than the workers need would only make new torrents wait behind old ones.
func (s *Store) shortQueue() int {
	return min(2*s.cfg.ScanBatch, 8*s.cfg.Concurrency)
}

// scanLoop scans once per poll interval. A scan that queued work and left some
// behind is followed early: after a pause while the queue is short, and once a
// worker has emptied it while it is a little longer. Otherwise the tick decides.
func (s *Store) scanLoop(ctx context.Context, scan func(context.Context, *scanReport) (int, error)) {
	tick := time.NewTicker(s.cfg.PollInterval)
	defer tick.Stop()
	for {
		var report scanReport
		admitted, err := scan(ctx, &report)
		if err != nil {
			s.metrics.admission.WithLabelValues("unavailable").Inc()
		}
		backlog := err == nil && admitted > 0 && report.more
		if !backlog || report.open >= s.shortQueue() {
			var hungry <-chan struct{}
			if backlog && report.open < 4*s.cfg.ScanBatch {
				select {
				case <-s.hungry: // from before this scan
				default:
				}
				hungry = s.hungry
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				continue
			case <-hungry:
				s.readAhead = true
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(report.pause()):
		}
		tick.Reset(s.cfg.PollInterval)
	}
}

// stepLoop runs ready steps, then waits for newly queued jobs or the tick,
// which also finds due retries and work queued by other processes. After a
// failed step only the tick counts, so failing work keeps its pace.
func (s *Store) stepLoop(ctx context.Context, step func(context.Context) (bool, error)) {
	tick := time.NewTicker(s.cfg.PollInterval)
	defer tick.Stop()
	var failures stepFailures
	for {
		wake := s.wake
		if err := drain(ctx, step); err != nil {
			failures.note(s.log(), err, time.Now())
			wake = nil
		} else {
			select {
			case s.hungry <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-wake:
		}
	}
}

func (s *Store) wakeWorkers(jobs int) {
	for range min(jobs, cap(s.wake)) {
		select {
		case s.wake <- struct{}{}:
		default:
			return
		}
	}
}

// drain runs ready steps back to back while they succeed, so a full queue is
// not paced to one step per poll tick. A stale lease (its inputs or the core
// policy changed, as for jobs queued before a release) was already settled, so
// draining continues. An empty queue or any other error returns to the
// caller's ticker, which keeps failing work at one attempt per tick.
func drain(ctx context.Context, run func(context.Context) (bool, error)) error {
	for ctx.Err() == nil {
		worked, err := run(ctx)
		if worked && errors.Is(err, ErrStale) {
			continue
		}
		if err != nil || !worked {
			return err
		}
	}
	return nil
}

// stepFailures reports at most one failed step per minute with the count since
// the last report, so a stalled queue is visible without flooding the log.
type stepFailures struct {
	last  time.Time
	count int
}

func (f *stepFailures) note(log *zap.SugaredLogger, err error, now time.Time) {
	f.count++
	if !f.last.IsZero() && now.Sub(f.last) < time.Minute {
		return
	}
	log.Warnw("processor step failed", "error", err, "failures", f.count)
	f.last, f.count = now, 0
}
