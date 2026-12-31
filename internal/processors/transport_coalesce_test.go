package processors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

// tcService answers each job by its name, the same alone and in a batch.
type tcService struct {
	*httptest.Server
	single, batches, batched, active, peak, widest atomic.Int32
	answer                                         func(v1.Job) (int, any)
	before                                         func(jobs int)      // runs before each answer
	refuse                                         func([]v1.Job) int  // HTTP status of a whole batch, 0 to answer it
	seen                                           func(*http.Request) // may watch for cancellation
}

func newTCService(t *testing.T) *tcService {
	s := &tcService{answer: func(j v1.Job) (int, any) { return http.StatusOK, result(j, "movie") }}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var jobs []v1.Job
		switch r.URL.Path {
		case "/v1/process", "/v2/process":
			s.single.Add(1)
			jobs = make([]v1.Job, 1)
			_ = json.NewDecoder(r.Body).Decode(&jobs[0])
		case "/v1/process_batch":
			s.batches.Add(1)
			var req v1.BatchRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			jobs = req.Jobs
			s.widest.Store(max(s.widest.Load(), int32(len(jobs))))
			if s.refuse != nil {
				if status := s.refuse(jobs); status != 0 {
					w.WriteHeader(status)
					return
				}
			}
			s.batched.Add(int32(len(jobs)))
		}
		now := s.active.Add(1)
		defer s.active.Add(-1)
		for p := s.peak.Load(); now > p && !s.peak.CompareAndSwap(p, now); p = s.peak.Load() {
		}
		if s.seen != nil {
			s.seen(r)
		}
		if s.before != nil {
			s.before(len(jobs))
		}
		if r.URL.Path != "/v1/process_batch" {
			status, body := s.answer(jobs[0])
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		out := v1.BatchResponse{Contract: v1.Contract, Processor: jobs[0].Processor}
		for _, j := range jobs {
			status, body := s.answer(j)
			raw, _ := json.Marshal(body)
			out.Results = append(out.Results, v1.BatchItemResult{Status: status, Body: raw})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(s.Close)
	return s
}

func tcJob(n int, kind string) v1.Job {
	j := syntheticMultiCapJob("synthetic-coalesce", "1.0.0")
	j.JobID = digest([]any{"synthetic-job", n, kind})
	j.InputRevision = digest([]any{"synthetic-input", n})
	j.Input.InfoHash = digest(n)[:40]
	j.Input.Name = fmt.Sprintf("Synthetic.%s.%d.mkv", kind, n)
	return j
}

// tcProven returns a coalescer that already knows that s answers batches.
func tcProven(s *tcService, tr *Transport, limit int) *coalescer {
	c := newCoalescer()
	key := coalesceKey{tr, s.URL, ""}
	c.queues[key] = &coalesceQueue{key: key, proven: true, limit: limit}
	return c
}

type tcAnswer struct {
	result v1.Result
	err    string
}

func tcAll(ctx context.Context, jobs []v1.Job, process func(context.Context, v1.Job) (v1.Result, error)) []tcAnswer {
	out := make([]tcAnswer, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Go(func() {
			r, err := process(ctx, j)
			if err != nil {
				out[i].err = err.Error() // a result next to an error is not used
				return
			}
			out[i].result = r
		})
	}
	wg.Wait()
	return out
}

func TestCoalescedAnswersEqualSingleAnswers(t *testing.T) {
	s := newTCService(t)
	kinds := []string{"Completed", "Tagged", "Abstained", "Deferred", "Failed", "Unbound", "WrongJob", "Malformed", "Busy", "Throttled", "Teapot", "Strict"}
	s.answer = func(j v1.Job) (int, any) {
		r := result(j, "movie")
		switch strings.Split(j.Input.Name, ".")[1] {
		case "Tagged":
			r.Proposal = &v1.Proposal{ContentType: "tv_show", AddTags: []string{"synthetic-tag"}}
			r.Reasons = []string{"synthetic_reason"}
		case "Abstained":
			r = v1.Result{Binding: j.Binding, Outcome: v1.Abstained}
		case "Deferred":
			r = v1.Result{Binding: j.Binding, Outcome: v1.Deferred, RetryAfterSeconds: 7}
		case "Failed":
			r = v1.Result{Binding: j.Binding, Outcome: v1.Failed, Reasons: []string{"synthetic_failure"}}
		case "Unbound":
			r.Binding = v1.Binding{}
		case "WrongJob":
			r.JobID = strings.Repeat("0", 64)
		case "Malformed":
			return http.StatusOK, map[string]any{"unknown_field": true}
		case "Busy":
			return http.StatusServiceUnavailable, map[string]any{}
		case "Throttled":
			return http.StatusTooManyRequests, map[string]any{}
		case "Teapot":
			return http.StatusTeapot, map[string]any{}
		case "Strict":
			if len(j.Capabilities) > 0 {
				return http.StatusBadRequest, map[string]any{}
			}
		}
		return http.StatusOK, r
	}
	var jobs []v1.Job
	for i := range 4 * len(kinds) {
		jobs = append(jobs, tcJob(i, kinds[i%len(kinds)]))
	}
	want := make([]tcAnswer, len(jobs))
	for i, j := range jobs {
		// A transport of its own: a strict answer changes how later jobs go out.
		want[i] = tcAll(t.Context(), []v1.Job{j}, func(ctx context.Context, j v1.Job) (v1.Result, error) {
			return NewTransport(10*time.Second).Process(ctx, s.URL, "", j)
		})[0]
	}
	s.batched.Store(0)
	tr := NewTransport(10 * time.Second)
	c := tcProven(s, tr, len(jobs))
	// Hold the first two calls until the rest waits, so that one batch has
	// every kind of answer in it.
	held := make(chan struct{})
	s.before = func(int) { <-held }
	go func() {
		defer close(held)
		q := c.queues[coalesceKey{tr, s.URL, ""}]
		for deadline := time.Now().Add(900 * time.Millisecond); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			c.mu.Lock()
			n := len(q.waiting)
			c.mu.Unlock()
			if n >= len(jobs)-2 {
				return
			}
		}
	}()
	got := tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
		return c.Process(ctx, tr, s.URL, "", j)
	})
	for i := range jobs {
		require.Equal(t, want[i], got[i], jobs[i].Input.Name)
	}
	require.EqualValues(t, len(jobs), s.batched.Load(), "every job was part of a batch")
	require.Greater(t, s.widest.Load(), int32(len(kinds)))
}

func TestCoalescerLearnsBatchesAndRespectsTheirBounds(t *testing.T) {
	s := newTCService(t)
	s.before = func(jobs int) { time.Sleep(5 * time.Millisecond) }
	tr, c := NewTransport(10*time.Second), newCoalescer()
	var n atomic.Int32
	var wg sync.WaitGroup
	for range 40 {
		wg.Go(func() {
			for i := n.Add(1); i <= 1200; i = n.Add(1) {
				j := tcJob(int(i), "Completed")
				r, err := c.Process(t.Context(), tr, s.URL, "", j)
				if err != nil || r.JobID != j.JobID {
					t.Errorf("job %d: %v", i, err)
				}
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1200, s.batched.Load()+s.single.Load(), "every job is sent once")
	require.Greater(t, s.batched.Load(), int32(1000))
	require.Greater(t, s.widest.Load(), int32(8))
	require.LessOrEqual(t, s.widest.Load(), int32(v1.MaxBatchJobs))
}

func TestCoalescerKeepsBatchesBelowTheBodyLimit(t *testing.T) {
	s := newTCService(t)
	tr := NewTransport(20 * time.Second)
	c := tcProven(s, tr, v1.MaxBatchJobs)
	jobs := make([]v1.Job, 40)
	for i := range jobs {
		jobs[i] = tcJob(i, "Completed")
		files := []v1.File{}
		for f := range 230 {
			files = append(files, v1.File{Path: fmt.Sprintf("Synthetic/%03d/%s.mkv", f, strings.Repeat("x", 900)), Size: 1})
		}
		count := int64(len(files))
		jobs[i].Input.Files, jobs[i].Input.FileCount = files, &count
		require.NoError(t, validateJob(jobs[i]))
	}
	for i, a := range tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
		return c.Process(ctx, tr, s.URL, "", j)
	}) {
		require.Empty(t, a.err, i)
	}
	require.Zero(t, s.single.Load(), "no batch was refused for its size")
	require.Greater(t, s.widest.Load(), int32(4))
	require.Less(t, s.widest.Load(), int32(20))
}

func TestCoalescerLeavesOldProcessorsAlone(t *testing.T) {
	s := newTCService(t)
	s.refuse = func([]v1.Job) int { return http.StatusNotFound }
	s.before = func(int) { time.Sleep(20 * time.Millisecond) }
	tr, c := NewTransport(10*time.Second), newCoalescer()
	jobs := make([]v1.Job, 24)
	for i := range jobs {
		jobs[i] = tcJob(i, "Completed")
	}
	process := func(ctx context.Context, j v1.Job) (v1.Result, error) { return c.Process(ctx, tr, s.URL, "", j) }
	for range 2 {
		for _, a := range tcAll(t.Context(), jobs, process) {
			require.Empty(t, a.err)
		}
	}
	require.EqualValues(t, 1, s.batches.Load(), "asked once, then remembered")
	require.EqualValues(t, 48, s.single.Load())
	require.Greater(t, s.peak.Load(), int32(8), "single requests still run at the same time")

	// One worker never has two requests to combine, so nothing changes for it.
	alone := newTCService(t)
	for i := range 5 {
		_, err := c.Process(t.Context(), tr, alone.URL, "", tcJob(i, "Completed"))
		require.NoError(t, err)
	}
	require.Zero(t, alone.batches.Load())
	require.EqualValues(t, 5, alone.single.Load())
}

func TestCoalescerIsolatesAJobThatBreaksBatches(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError, http.StatusRequestEntityTooLarge} {
		s := newTCService(t)
		bad := func(j v1.Job) bool { return strings.Contains(j.Input.Name, ".Poison.") }
		s.refuse = func(jobs []v1.Job) int {
			if slices.ContainsFunc(jobs, bad) {
				return status
			}
			return 0
		}
		s.answer = func(j v1.Job) (int, any) {
			if bad(j) {
				return http.StatusInternalServerError, map[string]any{}
			}
			return http.StatusOK, result(j, "movie")
		}
		s.before = func(int) { time.Sleep(5 * time.Millisecond) }
		tr := NewTransport(10 * time.Second)
		c := tcProven(s, tr, 8)
		jobs := []v1.Job{tcJob(0, "Poison")}
		for i := 1; i < 24; i++ {
			jobs = append(jobs, tcJob(i, "Completed"))
		}
		process := func(ctx context.Context, j v1.Job) (v1.Result, error) { return c.Process(ctx, tr, s.URL, "", j) }
		for i, a := range tcAll(t.Context(), jobs, process) {
			require.Equal(t, i == 0, a.err != "", "status %d, job %d: %s", status, i, a.err)
		}
		before := s.batches.Load()
		tcAll(t.Context(), jobs, process)
		require.Equal(t, before, s.batches.Load(), "batches rest after a failure")
	}
}

func TestCoalescerRestDoublesUntilABatchDoesWell(t *testing.T) {
	tr, c := NewTransport(10*time.Second), newCoalescer()
	q := &coalesceQueue{key: coalesceKey{transport: tr}}
	for _, want := range []time.Duration{30, 60, 120, 240, 480, 900, 900} {
		q.batches = 1
		c.record(q, 4, time.Second, true, errServiceBusy)
		require.Equal(t, want*time.Second, q.rest)
	}
	q.batches, q.limit = 1, 4
	c.record(q, 4, 10*time.Millisecond, true, nil)
	require.True(t, q.proven)
	require.Equal(t, 8, q.limit)
	require.Zero(t, q.rest)
}

func TestCoalescerDoesNotResendARateLimitedBatch(t *testing.T) {
	s := newTCService(t)
	s.refuse = func([]v1.Job) int { return http.StatusTooManyRequests }
	tr := NewTransport(10 * time.Second)
	c := tcProven(s, tr, 8)
	jobs := make([]v1.Job, 16)
	for i := range jobs {
		jobs[i] = tcJob(i, "Completed")
	}
	for _, a := range tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
		r, err := c.Process(ctx, tr, s.URL, "", j)
		require.True(t, IsRateLimited(err))
		return r, err
	}) {
		require.Equal(t, "service_unavailable", a.err)
	}
	require.Zero(t, s.single.Load())
}

func TestCoalescerKeepsDeadlinesApart(t *testing.T) {
	s := newTCService(t)
	release, canceled := make(chan struct{}), make(chan struct{})
	s.seen = func(r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
			close(canceled)
		}
	}
	tr := NewTransport(10 * time.Second)
	c := tcProven(s, tr, 2)
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	// Both share one call; the first gives up, the second gets its answer.
	c.mu.Lock() // hold the calls back until both jobs wait
	q := c.queues[coalesceKey{tr, s.URL, ""}]
	q.batches = coalesceRequests
	c.mu.Unlock()
	wg.Go(func() {
		_, err := c.Process(short, tr, s.URL, "", tcJob(1, "Completed"))
		require.ErrorIs(t, err, errTransportFailed)
		close(release)
	})
	wg.Go(func() {
		_, err := c.Process(t.Context(), tr, s.URL, "", tcJob(2, "Completed"))
		require.NoError(t, err)
	})
	for {
		c.mu.Lock()
		if len(q.waiting) == 2 {
			q.batches = 0
			c.start(q)
			c.mu.Unlock()
			break
		}
		c.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	wg.Wait()
	require.EqualValues(t, 1, s.batches.Load())

	// A call that nobody waits for any more is canceled.
	release = make(chan struct{})
	short, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Process(short, tr, s.URL, "", tcJob(3, "Completed"))
	require.ErrorIs(t, err, errTransportFailed)
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the abandoned call was not canceled")
	}
}

func TestCoalescerGivesUpOnAnEndpointThatIsSlowPerJob(t *testing.T) {
	s := newTCService(t)
	s.before = func(jobs int) { time.Sleep(time.Duration(jobs) * 60 * time.Millisecond) }
	tr := NewTransport(200 * time.Millisecond) // quick is 50 ms
	c := newCoalescer()
	jobs := make([]v1.Job, 48)
	for i := range jobs {
		jobs[i] = tcJob(i, "Completed")
	}
	for i, a := range tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		time.Sleep(time.Duration(rqSpread(j)) * time.Millisecond)
		return c.Process(ctx, tr, s.URL, "", j)
	}) {
		require.Empty(t, a.err, i)
	}
	require.LessOrEqual(t, s.batched.Load(), int32(12), "most jobs went out alone")
}

// rqSpread spreads synthetic jobs over a second by their identity.
func rqSpread(j v1.Job) int { return int(j.JobID[0]) * int(j.JobID[1]) % 1000 }
