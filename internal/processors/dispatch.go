package processors

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

// Scheduling hints are private to a worker process. Each process starts with
// the oldest due job and reserves every other successful claim for that order.
// Hints never grant a lease or alter a prepared job, a retry time or a review.
type dispatchOrder struct {
	gate chan struct{}
	turns
	retryAfter      time.Time
	leaseProjection bool

	mu      sync.Mutex
	waiting []*claimWaiter // workers that want a lease, in order of arrival
}

type claimWaiter struct {
	ctx context.Context
	ch  chan claimed
}

type turns struct {
	mappedTurn bool
	mapped     []string
}

// claimed is what one worker gets from a claim that another one made for it.
type claimed struct {
	lease *Lease
	err   error
}

// maxClaims bounds the leases of one claim, and with it how long the claim
// holds up other processes.
const maxClaims = 8

func (order *dispatchOrder) wait(ctx context.Context) *claimWaiter {
	self := &claimWaiter{ctx: ctx, ch: make(chan claimed, 1)}
	order.mu.Lock()
	defer order.mu.Unlock()
	order.waiting = append(order.waiting, self)
	return self
}

// leave withdraws a worker. It is false if a claim already includes the worker.
func (order *dispatchOrder) leave(self *claimWaiter) bool {
	order.mu.Lock()
	defer order.mu.Unlock()
	i := slices.Index(order.waiting, self)
	if i < 0 {
		return false
	}
	order.waiting = slices.Delete(order.waiting, i, i+1)
	return true
}

// take withdraws the worker that will claim and up to maxClaims-1 live waiters
// it claims for. Each returned waiter must then get an answer. Waiters whose
// context is already canceled are answered immediately without claiming a lease
// for them. It takes nobody if self was taken before or is already canceled.
func (order *dispatchOrder) take(self *claimWaiter) (others []*claimWaiter, taken bool) {
	order.mu.Lock()
	defer order.mu.Unlock()
	i := slices.Index(order.waiting, self)
	if i < 0 {
		return nil, true
	}
	order.waiting = slices.Delete(order.waiting, i, i+1)
	if self.ctx.Err() != nil {
		return nil, false
	}
	consumed := 0
	for consumed < len(order.waiting) && len(others) < maxClaims-1 {
		w := order.waiting[consumed]
		consumed++
		if err := w.ctx.Err(); err != nil {
			w.ch <- claimed{err: err}
			continue
		}
		others = append(others, w)
	}
	if consumed > 0 {
		order.waiting = slices.Delete(order.waiting, 0, consumed)
	}
	return others, false
}

// deliver hands an already-committed lease to the oldest live waiter, pruning
// any canceled waiters ahead of it. It returns false if no live waiter exists.
func (order *dispatchOrder) deliver(lease *Lease) bool {
	if lease == nil {
		return false
	}
	order.mu.Lock()
	defer order.mu.Unlock()
	consumed := 0
	delivered := false
	for consumed < len(order.waiting) {
		w := order.waiting[consumed]
		consumed++
		if err := w.ctx.Err(); err != nil {
			w.ch <- claimed{err: err}
			continue
		}
		w.ch <- claimed{lease: lease}
		delivered = true
		break
	}
	if consumed > 0 {
		order.waiting = slices.Delete(order.waiting, 0, consumed)
	}
	return delivered
}

// liveWaiting reports how many queued waiters still have a live context.
func (order *dispatchOrder) liveWaiting() int {
	order.mu.Lock()
	defer order.mu.Unlock()
	n := 0
	for _, w := range order.waiting {
		if w.ctx.Err() == nil {
			n++
		}
	}
	return n
}

// batchClaimContext bounds a shared claim by timeout and cancels early only
// when every participant context in batch has ended.
func batchClaimContext(batch []*claimWaiter, timeout time.Duration) (context.Context, context.CancelFunc) {
	if len(batch) == 1 {
		return context.WithTimeout(batch[0].ctx, timeout)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	var remaining atomic.Int32
	remaining.Store(int32(len(batch)))
	stops := make([]func() bool, 0, len(batch))
	for _, w := range batch {
		if w.ctx.Err() != nil {
			if remaining.Add(-1) == 0 {
				cancel()
			}
			continue
		}
		stops = append(stops, context.AfterFunc(w.ctx, func() {
			if remaining.Add(-1) == 0 {
				cancel()
			}
		}))
	}
	return ctx, func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
}

// choose returns up to n of the due jobs in the order in which n claims would
// take them one by one, and the turns after those claims. preferred holds the
// due hints and oldest all due jobs, both oldest first and up to n.
func (order turns) choose(n int, preferred, oldest []string, alternate bool) ([]string, turns) {
	order.mapped = slices.Clone(order.mapped)
	var ids []string
	for len(ids) < n {
		left := func(id string) bool { return !slices.Contains(ids, id) }
		i := -1
		if alternate && order.mappedTurn {
			i = slices.IndexFunc(preferred, func(id string) bool { return left(id) && slices.Contains(order.mapped, id) })
		}
		from := preferred
		if i < 0 {
			from, i = oldest, slices.IndexFunc(oldest, left)
		}
		if i < 0 {
			order.mapped = nil
			break
		}
		ids = append(ids, from[i])
		if alternate {
			order.claimed(from[i])
		}
	}
	return ids, order
}

func (order *turns) claimed(id string) {
	if i := slices.Index(order.mapped, id); i >= 0 {
		order.mapped = slices.Delete(order.mapped, i, i+1)
	} else if order.mappedTurn {
		// Another process, epoch change or retry may have consumed every hint.
		order.mapped = nil
	}
	order.mappedTurn = !order.mappedTurn
}

// Look up a bounded batch outside both the capacity reservation and the epoch
// lock. The retained source is the snapshot taken before processor execution.
func (s *Store) loadMappedJobs(ctx context.Context) error {
	if len(s.dispatch.mapped) != 0 || time.Now().Before(s.dispatch.retryAfter) {
		return nil
	}
	p, err := s.pool.Get()
	if err != nil {
		return err
	}
	hintCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	rows, err := p.Query(hintCtx, `WITH ready AS MATERIALIZED (
 SELECT job_id,source,available_at,created_at FROM processor_jobs
 WHERE epoch=(SELECT epoch FROM processor_control WHERE singleton)
 AND state IN('queued','deferred') AND available_at<=statement_timestamp()
 ORDER BY available_at,created_at,job_id LIMIT $1
) SELECT job_id FROM ready WHERE source #>> '{contents,0,content_type}' IN ('movie','tv_show')
 AND source #>> '{contents,0,content_source}' IN ('tmdb','tvdb')
 AND coalesce(source #>> '{contents,0,content_id}','')<>''
 ORDER BY available_at,created_at,job_id LIMIT 32`, min(1000, s.cfg.QueueCapacity))
	if err != nil {
		return err
	}
	s.dispatch.mapped, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err == nil && len(s.dispatch.mapped) == 0 {
		s.dispatch.retryAfter = time.Now().Add(s.cfg.PollInterval)
	}
	return err
}

// reserve limits the workers' longer transactions to half of the pool that they
// share with the rest of the process. The answers of a batch arrive together,
// and applying them all at once must not leave searches without a connection.
func (s *Store) reserve(ctx context.Context) (func(), error) {
	slots := s.slots()
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
