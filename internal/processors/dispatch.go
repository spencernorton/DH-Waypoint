package processors

import (
	"context"
	"slices"
	"sync"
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
	waiting []chan claimed // workers that want a lease, in order of arrival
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

func (order *dispatchOrder) wait() chan claimed {
	self := make(chan claimed, 1)
	order.mu.Lock()
	defer order.mu.Unlock()
	order.waiting = append(order.waiting, self)
	return self
}

// leave withdraws a worker. It is false if a claim already includes the worker.
func (order *dispatchOrder) leave(self chan claimed) bool {
	order.mu.Lock()
	defer order.mu.Unlock()
	i := slices.Index(order.waiting, self)
	if i < 0 {
		return false
	}
	order.waiting = slices.Delete(order.waiting, i, i+1)
	return true
}

// take withdraws the worker that will claim and those it claims for. Each of
// them must then get an answer. It takes nobody if self was taken before.
func (order *dispatchOrder) take(self chan claimed) (others []chan claimed, taken bool) {
	if !order.leave(self) {
		return nil, true
	}
	order.mu.Lock()
	defer order.mu.Unlock()
	n := min(maxClaims-1, len(order.waiting))
	others = slices.Clone(order.waiting[:n])
	order.waiting = slices.Delete(order.waiting, 0, n)
	return others, false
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
	s.slotsOnce.Do(func() {
		n := s.cfg.Concurrency
		if p, err := s.pool.Get(); err == nil {
			n = min(n, max(2, int(p.Config().MaxConns)/2))
		}
		s.slots = make(chan struct{}, n)
	})
	select {
	case s.slots <- struct{}{}:
		return func() { <-s.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
