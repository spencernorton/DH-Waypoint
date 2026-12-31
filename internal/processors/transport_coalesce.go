package processors

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	v2 "github.com/spencernorton/DH-Waypoint/processorapi/v2"
)

const (
	// coalesceRequests is how many batch calls one queue has under way at a
	// time: one to work on and one ready to follow.
	coalesceRequests = 2
	// coalesceQuick bounds how long a batch should take and how long a job waits
	// for one before it goes out alone. See quick.
	coalesceQuick = time.Second
	// coalesceRest is how long jobs go out one by one after a failed batch, or
	// when the endpoint is too slow for batches. It doubles each time until a
	// batch does well, up to the strict fallback TTL.
	coalesceRest = 30 * time.Second
	// coalesceBody leaves room for the envelope of a batch.
	coalesceBody = v1.MaxBatchBody - 64<<10
)

// errSendAlone tells a step to send its own request, as without batches.
var errSendAlone = errors.New("send_alone")

// coalescer combines the requests of steps that run at the same time into
// batch calls. Every step keeps its own lease, deadline, attempt and result: if
// a batch fails as a whole or refuses an item, the step sends its own request.
// An endpoint without the batch call gets the same requests as before.
//
// Jobs of the v1 and v2 contracts have separate queues and batch calls. A
// failed v2 batch is stricter, see again: only a refused one is sent again job
// by job, not one that timed out, met a limit or got an unusable answer.
type coalescer struct {
	rest     time.Duration // coalesceRest outside tests
	mu       sync.Mutex
	queues   map[coalesceKey]*coalesceQueue // v1
	queuesV2 map[coalesceKeyV2]*coalesceQueue
}

type coalesceKey struct {
	transport      *Transport
	endpoint, auth string
}

// coalesceKeyV2 has the processor too, because the response to a v2 batch names
// one processor for all of its jobs.
type coalesceKeyV2 struct {
	coalesceKey
	processor v1.Identity
}

type coalesceQueue struct {
	key        coalesceKey
	contract   string // of all jobs in the queue; v1 if empty
	proven     bool   // the endpoint answers batch calls
	probing    bool
	alone      int           // single requests under way
	batches    int           // batch calls under way
	limit      int           // jobs per batch
	single     time.Duration // of the last single request
	rest       time.Duration // the last pause without batches
	aloneUntil time.Time
	waiting    []*coalesceItem
}

type coalesceItem struct {
	ctx  context.Context
	job  v1.Job
	size int
	done chan BatchOutcome // buffered for its only value
}

func newCoalescer() *coalescer {
	return &coalescer{rest: coalesceRest, queues: map[coalesceKey]*coalesceQueue{}, queuesV2: map[coalesceKeyV2]*coalesceQueue{}}
}

// queue returns the queue for jobs like j. The caller holds the lock.
func (c *coalescer) queue(key coalesceKey, j v1.Job) *coalesceQueue {
	if j.Contract == v2.Contract {
		k := coalesceKeyV2{key, j.Processor}
		if c.queuesV2[k] == nil {
			c.queuesV2[k] = &coalesceQueue{key: key, contract: v2.Contract}
		}
		return c.queuesV2[k]
	}
	if c.queues[key] == nil {
		c.queues[key] = &coalesceQueue{key: key, contract: v1.Contract}
	}
	return c.queues[key]
}

// Process returns what Transport.Process returns for this job.
func (c *coalescer) Process(ctx context.Context, t *Transport, endpoint, auth string, j v1.Job) (v1.Result, error) {
	var item *coalesceItem
	if !t.sendsAlone(endpoint, j.Contract) && validateJob(j) == nil {
		if raw, err := json.Marshal(j); err == nil && len(raw) <= v1.MaxBody {
			item = &coalesceItem{ctx: ctx, job: j, size: len(raw) + 1, done: make(chan BatchOutcome, 1)}
		}
	}
	c.mu.Lock()
	q := c.queue(coalesceKey{t, endpoint, auth}, j)
	// Until a batch call has worked, one job at a time tries it, in a batch of
	// its own, and only while other requests are under way.
	probe := !q.proven && !q.probing && q.alone > 0
	if item != nil && !time.Now().Before(q.aloneUntil) && (q.proven || probe) {
		if probe {
			q.probing, q.limit = true, 1
		}
		q.waiting = append(q.waiting, item)
		c.start(q)
		c.mu.Unlock()
		if out := c.wait(ctx, q, item); !errors.Is(out.Err, errSendAlone) {
			return out.Result, out.Err
		}
		c.mu.Lock()
	}
	q.alone++
	c.mu.Unlock()
	start := time.Now()
	defer func() {
		c.mu.Lock()
		q.alone--
		q.single = time.Since(start)
		c.mu.Unlock()
	}()
	return t.Process(ctx, endpoint, auth, j)
}

// quick is coalesceQuick, or less with a short request timeout.
func (q *coalesceQueue) quick() time.Duration {
	if t := q.key.transport.client.Timeout; t > 0 {
		return min(coalesceQuick, t/4)
	}
	return coalesceQuick
}

func (c *coalescer) wait(ctx context.Context, q *coalesceQueue, item *coalesceItem) BatchOutcome {
	patience := time.NewTimer(q.quick())
	defer patience.Stop()
	select {
	case out := <-item.done:
		return out
	case <-patience.C:
		if c.withdraw(q, item) {
			return BatchOutcome{Err: errSendAlone}
		}
	case <-ctx.Done():
	}
	select {
	case out := <-item.done:
		return out
	case <-ctx.Done():
		c.withdraw(q, item)
		// The same as for a single request that ran out of time.
		return BatchOutcome{Err: errTransportFailed}
	}
}

// withdraw reports whether the job was still waiting for a batch.
func (c *coalescer) withdraw(q *coalesceQueue, item *coalesceItem) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.Index(q.waiting, item)
	if i >= 0 {
		q.waiting = slices.Delete(q.waiting, i, i+1)
	}
	return i >= 0
}

// start sends waiting jobs while a call is free. What arrives while all are
// busy forms the next batch, so nothing waits for a batch to fill up.
func (c *coalescer) start(q *coalesceQueue) {
	for q.batches < coalesceRequests && len(q.waiting) > 0 {
		n, size := 0, 0
		for n < min(q.limit, len(q.waiting)) && (n == 0 || size+q.waiting[n].size <= coalesceBody) {
			size += q.waiting[n].size
			n++
		}
		items := slices.Clone(q.waiting[:n])
		q.waiting = slices.Delete(q.waiting, 0, n)
		q.batches++
		go c.send(q, items, q.alone == 0)
	}
}

func (c *coalescer) send(q *coalesceQueue, items []*coalesceItem, clean bool) {
	// The call lasts as long as any of its steps still waits for it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var left atomic.Int32
	left.Store(int32(len(items)))
	jobs := make([]v1.Job, len(items))
	for i, item := range items {
		jobs[i] = item.job
		defer context.AfterFunc(item.ctx, func() {
			if left.Add(-1) == 0 {
				cancel()
			}
		})()
	}
	start := time.Now()
	sendBatch := q.key.transport.sendBatch
	if q.contract == v2.Contract {
		sendBatch = q.key.transport.sendBatchV2
	}
	outcomes, err := sendBatch(ctx, q.key.endpoint, q.key.auth, jobs)

	c.mu.Lock()
	refused := c.record(q, len(items), time.Since(start), clean, err)
	c.mu.Unlock()
	for i, item := range items {
		switch {
		case err != nil:
			item.done <- BatchOutcome{Err: q.again(err)}
		case q.contract != v2.Contract && errors.Is(outcomes[i].Err, errBadRequest):
			// A v1 job refused with 400 may need the strict v1 form.
			item.done <- BatchOutcome{Err: errSendAlone}
		default:
			item.done <- outcomes[i]
		}
	}
	unsent := errSendAlone
	if q.contract == v2.Contract && IsTransportUnavailable(err) {
		// All of them at once would hit an endpoint that is down or throttling.
		unsent = err
	}
	for _, item := range refused {
		item.done <- BatchOutcome{Err: unsent}
	}
}

// again returns errSendAlone if the jobs of a batch that failed with err should
// go out one by one, or else the error for their steps.
func (q *coalesceQueue) again(err error) error {
	if q.contract == v2.Contract {
		// Only if the endpoint has no batch call or refused this one.
		if errors.Is(err, errNotFound) || errors.Is(err, errBadRequest) {
			return errSendAlone
		}
		return err
	}
	if IsRateLimited(err) {
		// Sending the jobs again one by one would ignore the limit.
		return err
	}
	return errSendAlone
}

// record updates the queue after a batch call of n jobs and starts the next.
// It returns the waiting jobs if no batch is to take them. clean means that no
// single request was under way that could have delayed the call.
func (c *coalescer) record(q *coalesceQueue, n int, took time.Duration, clean bool, err error) []*coalesceItem {
	q.batches--
	q.probing = false
	switch {
	case q.contract == v2.Contract && IsRateLimited(err):
		// The waiting jobs would meet the same limit. Later ones still go in
		// batches, which are fewer requests than single ones.
		refused := q.waiting
		q.waiting = nil
		return refused
	case err == nil && c.resize(q, n, took, clean), IsRateLimited(err):
		c.start(q)
		return nil
	case errors.Is(err, errNotFound):
		q.key.transport.noBatch(q.key.endpoint, q.contract)
		q.aloneUntil = time.Now().Add(q.key.transport.effectiveStrictTTL())
	default:
		// The endpoint is slow, or it or one of the jobs breaks batches. For a
		// while every job goes alone, so that a bad one cannot hold up others.
		q.rest = min(max(c.rest, 2*q.rest), q.key.transport.effectiveStrictTTL())
		q.aloneUntil = time.Now().Add(q.rest)
	}
	q.proven = false
	refused := q.waiting
	q.waiting = nil
	return refused
}

// resize sets the size of the next batches after a good one. It reports false
// if batches would take too long.
func (c *coalescer) resize(q *coalesceQueue, n int, took time.Duration, clean bool) bool {
	grown := q.limit
	if n >= q.limit {
		grown = min(2*q.limit, v1.MaxBatchJobs)
	}
	if clean {
		// Assume that every job of a batch costs the same.
		grown = min(grown, int(q.quick()*time.Duration(n)/max(took, time.Microsecond)))
		if grown > 1 {
			q.rest = 0
		}
	} else if n > 1 && took > q.quick() && took > q.single*3/2 {
		// The call competed with single requests. It has to be about as fast
		// as one of those, or the endpoint works through a batch job by job.
		return false
	}
	q.limit = max(1, grown)
	q.proven = grown > 1
	return q.proven
}
