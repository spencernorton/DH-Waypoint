package processors

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	v2 "github.com/spencernorton/DH-Waypoint/processorapi/v2"
)

const (
	// coalesceRequests is how many batch calls of one contract an endpoint gets
	// at a time: one to work on and one ready to follow.
	coalesceRequests = 2
	// coalesceSingles is how many single requests an endpoint gets at a time
	// for both contracts together. With the batch calls that makes 13 at most,
	// so a processor that takes 16 has room left for admission.
	coalesceSingles = 9
	// coalesceQueues is how many queues are kept. Beyond it, the queue that has
	// been idle for longest makes room for a new one.
	coalesceQueues = 32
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
//
// All queues of an endpoint share its bounds. A step that cannot send yet
// waits until its own deadline at most.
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
	contract   string        // of all jobs in the queue; v1 if empty
	proven     bool          // the endpoint answers batch calls
	probing    bool          // a first batch call is due or under way
	users      int           // calls of Process
	used       time.Time     // end of the last one
	slots      chan struct{} // holds one value per single request to the endpoint
	alone      int           // single requests under way or waiting for a slot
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
	k := coalesceKeyV2{key, j.Processor}
	q := c.queues[key]
	if j.Contract == v2.Contract {
		q = c.queuesV2[k]
	}
	if q == nil {
		c.evict()
		if j.Contract == v2.Contract {
			q = &coalesceQueue{key: key, contract: v2.Contract}
			c.queuesV2[k] = q
		} else {
			q = &coalesceQueue{key: key, contract: v1.Contract}
			c.queues[key] = q
		}
	}
	if q.slots == nil {
		for _, other := range c.siblings(q) {
			if other.slots != nil {
				q.slots = other.slots
			}
		}
		if q.slots == nil {
			q.slots = make(chan struct{}, coalesceSingles)
		}
	}
	return q
}

func (c *coalescer) all() []*coalesceQueue {
	return slices.AppendSeq(slices.Collect(maps.Values(c.queues)), maps.Values(c.queuesV2))
}

// siblings returns the other queues of the same endpoint.
func (c *coalescer) siblings(q *coalesceQueue) []*coalesceQueue {
	return slices.DeleteFunc(c.all(), func(other *coalesceQueue) bool {
		return other == q || other.key.transport != q.key.transport ||
			strings.TrimRight(other.key.endpoint, "/") != strings.TrimRight(q.key.endpoint, "/")
	})
}

// evict makes room for a new queue. A processor that registers again and again
// with new artifacts would otherwise leave a queue behind each time.
func (c *coalescer) evict() {
	all := c.all()
	slices.SortFunc(all, func(a, b *coalesceQueue) int { return a.used.Compare(b.used) })
	left := len(all)
	for _, q := range all {
		if left < coalesceQueues {
			return
		}
		if q.users > 0 || q.batches > 0 {
			continue
		}
		maps.DeleteFunc(c.queues, func(_ coalesceKey, other *coalesceQueue) bool { return other == q })
		maps.DeleteFunc(c.queuesV2, func(_ coalesceKeyV2, other *coalesceQueue) bool { return other == q })
		left--
	}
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
	q.users++
	defer func() {
		c.mu.Lock()
		q.users--
		q.used = time.Now()
		c.mu.Unlock()
	}()
	// Until a batch call has worked, one job at a time tries it, in a batch of
	// its own, and only while other requests are under way. Jobs that arrive
	// meanwhile wait for the outcome.
	slot := false
	// Discovery can finish between encoding the job and acquiring the lock.
	if item != nil && !t.sendsAlone(endpoint, j.Contract) && !time.Now().Before(q.aloneUntil) && (q.proven || q.probing || q.alone > 0) {
		if !q.proven && !q.probing {
			q.probing, q.limit = true, 1
		}
		q.waiting = append(q.waiting, item)
		c.start(q)
		c.mu.Unlock()
		var out BatchOutcome
		if out, slot = c.wait(ctx, q, item); !errors.Is(out.Err, errSendAlone) {
			return out.Result, out.Err
		}
		c.mu.Lock()
	}
	q.alone++
	c.mu.Unlock()
	var start time.Time
	defer func() {
		c.mu.Lock()
		q.alone--
		if slot {
			q.single = time.Since(start)
			<-q.slots
		}
		c.mu.Unlock()
	}()
	if !slot {
		select {
		case q.slots <- struct{}{}:
			slot = true
		case <-ctx.Done():
			// The same as for a request that ran out of time.
			return v1.Result{}, errTransportFailed
		}
	}
	start = time.Now()
	return t.Process(ctx, endpoint, auth, j)
}

// quick is coalesceQuick, or less with a short request timeout.
func (q *coalesceQueue) quick() time.Duration {
	if t := q.key.transport.client.Timeout; t > 0 {
		return min(coalesceQuick, t/4)
	}
	return coalesceQuick
}

// wait returns the answer to the job, or errSendAlone if the step has to send
// its own request. The step then may already have a slot for it.
func (c *coalescer) wait(ctx context.Context, q *coalesceQueue, item *coalesceItem) (out BatchOutcome, slot bool) {
	patience := time.NewTimer(q.quick())
	defer patience.Stop()
	select {
	case out := <-item.done:
		return out, false
	case <-patience.C:
		// Take whatever comes first, a slot or a batch.
		select {
		case out := <-item.done:
			return out, false
		case q.slots <- struct{}{}:
			if c.withdraw(q, item) {
				return BatchOutcome{Err: errSendAlone}, true
			}
			<-q.slots // a batch has the job
		case <-ctx.Done():
		}
	case <-ctx.Done():
	}
	select {
	case out := <-item.done:
		return out, false
	case <-ctx.Done():
		c.withdraw(q, item)
		// The same as for a single request that ran out of time.
		return BatchOutcome{Err: errTransportFailed}, false
	}
}

// withdraw reports whether the job was still waiting for a batch.
func (c *coalescer) withdraw(q *coalesceQueue, item *coalesceItem) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	i := slices.Index(q.waiting, item)
	if i >= 0 {
		q.waiting = slices.Delete(q.waiting, i, i+1)
		if len(q.waiting) == 0 && q.batches == 0 {
			q.probing = false // it never got its turn
		}
	}
	return i >= 0
}

// start sends waiting jobs while a call is free. What arrives while all are
// busy forms the next batch, so nothing waits for a batch to fill up.
func (c *coalescer) start(q *coalesceQueue) {
	if len(q.waiting) == 0 {
		return
	}
	free := coalesceRequests - q.batches
	for _, other := range c.siblings(q) {
		if (other.contract == v2.Contract) == (q.contract == v2.Contract) {
			free -= other.batches
		}
	}
	if q.probing {
		free = min(free, 1-q.batches)
	}
	for ; free > 0 && len(q.waiting) > 0; free-- {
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
	probe := q.probing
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
	if q.contract == v2.Contract && (IsRateLimited(err) || IsTransportUnavailable(err) && !probe) {
		// They would meet the same limit or outage. But one failed job of a
		// probe says little about the others: they still get their own request.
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
	// A missing route or a v2 throttling response also applies to waiting
	// jobs under other identities on the same endpoint. Settle them before
	// offering that endpoint another batch. Already sent calls finish normally.
	missing := errors.Is(err, errNotFound)
	if missing || q.contract == v2.Contract && IsRateLimited(err) {
		var refused []*coalesceItem
		for _, other := range append(c.siblings(q), q) {
			if (other.contract == v2.Contract) != (q.contract == v2.Contract) {
				continue
			}
			if missing {
				other.key.transport.noBatch(other.key.endpoint, other.contract)
				other.proven = false
			}
			if other.batches == 0 {
				other.probing = false
			}
			refused = append(refused, other.waiting...)
			other.waiting = nil
		}
		return refused
	}
	for _, other := range c.siblings(q) {
		c.start(other) // first, so that no queue keeps all calls to itself
	}
	switch {
	case err == nil && c.resize(q, n, took, clean), IsRateLimited(err):
		c.start(q)
		return nil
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
