package processors

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	v2 "github.com/spencernorton/DH-Waypoint/processorapi/v2"
	"github.com/stretchr/testify/require"
)

// tc2Service has the single and batch calls of both contracts. It refuses jobs
// that reach the wrong one.
type tc2Service struct {
	*httptest.Server
	mu           sync.Mutex
	calls        map[string]int // by path
	jobs         map[string]int // by path
	widest       int
	hashes       map[string]bool                                                       // of batched v2 jobs
	active, peak map[string]int                                                        // requests under way, by path, "single" and "all"
	before       func(path string, jobs int)                                           // runs before each answer
	refuse       func(path string) int                                                 // HTTP status of a call, 0 to answer it
	answer       func(path string, j v1.Job) (int, any)                                // one result
	rewrite      func(v1.BatchResponse, []v1.Job) any                                  // a v2 batch response
	hang         func(w http.ResponseWriter, r *http.Request, path string) (done bool) // instead of an answer
}

func newTC2Service(t *testing.T) *tc2Service {
	s := &tc2Service{calls: map[string]int{}, jobs: map[string]int{}, hashes: map[string]bool{}, active: map[string]int{}, peak: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		contract := v1.Contract
		if strings.HasPrefix(path, "/v2/") {
			contract = v2.Contract
		}
		batch := strings.HasSuffix(path, "/process_batch")
		req := v1.BatchRequest{Contract: contract, Jobs: make([]v1.Job, 1)}
		var err error
		if batch {
			err = json.Unmarshal(raw, &req)
		} else {
			err = json.Unmarshal(raw, &req.Jobs[0])
		}
		if err != nil || req.Contract != contract || len(req.Jobs) == 0 || len(req.Jobs) > v2.MaxBatchJobs || len(raw) > v2.MaxBatchBody {
			t.Errorf("%s: bad request: %v", path, err)
		}
		kinds := []string{path, "all"}
		if !batch {
			kinds = append(kinds, "single")
		}
		defer func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, kind := range kinds {
				s.active[kind]--
			}
		}()
		s.mu.Lock()
		for _, kind := range kinds {
			s.active[kind]++
			s.peak[kind] = max(s.peak[kind], s.active[kind])
		}
		s.calls[path]++
		s.jobs[path] += len(req.Jobs)
		for _, j := range req.Jobs {
			if validateJob(j) != nil || j.Contract != contract || j.Processor != req.Jobs[0].Processor {
				t.Errorf("%s: a job that does not belong there", path)
			}
			if batch && contract == v2.Contract {
				s.hashes[j.Input.InfoHash] = true
				s.widest = max(s.widest, len(req.Jobs))
			}
		}
		s.mu.Unlock()
		if s.hang != nil && s.hang(w, r, path) {
			return
		}
		if s.before != nil {
			s.before(path, len(req.Jobs))
		}
		w.Header().Set("Content-Type", "application/json")
		if s.refuse != nil {
			if status := s.refuse(path); status != 0 {
				w.WriteHeader(status)
				return
			}
		}
		answer := func(j v1.Job) (int, any) {
			if s.answer != nil {
				return s.answer(path, j)
			}
			return http.StatusOK, result(j, "movie")
		}
		if !batch {
			status, body := answer(req.Jobs[0])
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		out := v1.BatchResponse{Contract: contract, Processor: req.Jobs[0].Processor}
		for _, j := range req.Jobs {
			status, body := answer(j)
			raw, _ := json.Marshal(body)
			out.Results = append(out.Results, v1.BatchItemResult{Status: status, Body: raw})
		}
		if s.rewrite != nil && contract == v2.Contract {
			_ = json.NewEncoder(w).Encode(s.rewrite(out, req.Jobs))
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *tc2Service) count(path string) (calls, jobs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[path], s.jobs[path]
}

func (s *tc2Service) highest(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peak[kind]
}

func (s *tc2Service) underWay(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[kind]
}

// tc2Job is a v2 job with a full SHA-256, or a SHA-1 for every third.
func tc2Job(n int, kind string) v1.Job {
	j := tcJob(n, kind)
	j.Contract = v2.Contract
	j.JobID = digest([]any{"synthetic-v2-job", n, kind})
	if n%3 != 0 {
		j.Input.InfoHash = digest([]any{"synthetic-v2", n})
	}
	return j
}

func tc2Jobs(n int) []v1.Job {
	jobs := make([]v1.Job, n)
	for i := range jobs {
		jobs[i] = tc2Job(i, "Completed")
	}
	return jobs
}

func tc2Queue(c *coalescer, tr *Transport, endpoint string, j v1.Job) *coalesceQueue {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.queue(coalesceKey{tr, endpoint, ""}, j)
}

// tc2Together sends jobs of one queue so that they form batches of up to limit:
// the calls start when all jobs wait.
func tc2Together(t *testing.T, c *coalescer, tr *Transport, endpoint string, limit int, jobs []v1.Job) []tcAnswer {
	t.Helper()
	q := tc2Queue(c, tr, endpoint, jobs[0])
	c.mu.Lock()
	q.proven, q.limit, q.batches = true, limit, coalesceRequests
	c.mu.Unlock()
	go func() {
		for deadline := time.Now().Add(900 * time.Millisecond); ; time.Sleep(time.Millisecond) {
			c.mu.Lock()
			if len(q.waiting) == len(jobs) || time.Now().After(deadline) {
				q.batches = 0
				c.start(q)
				c.mu.Unlock()
				return
			}
			c.mu.Unlock()
		}
	}()
	return tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
		return c.Process(ctx, tr, endpoint, "", j)
	})
}

func TestV2BatchAnswersEqualSingleAnswers(t *testing.T) {
	s := newTC2Service(t)
	kinds := []string{"Completed", "Abstained", "Deferred", "Failed", "Malformed", "Invalid", "Refused", "Busy", "Throttled", "Teapot"}
	s.answer = func(_ string, j v1.Job) (int, any) {
		r := result(j, "movie")
		switch strings.Split(j.Input.Name, ".")[1] {
		case "Abstained":
			r = v1.Result{Binding: j.Binding, Outcome: v1.Abstained}
		case "Deferred":
			r = v1.Result{Binding: j.Binding, Outcome: v1.Deferred, RetryAfterSeconds: 7}
		case "Failed":
			r = v1.Result{Binding: j.Binding, Outcome: v1.Failed, Reasons: []string{"synthetic_failure"}}
		case "Malformed":
			return http.StatusOK, map[string]any{"unknown_field": true}
		case "Invalid":
			r.Outcome = "synthetic_outcome"
		case "Refused":
			return http.StatusBadRequest, map[string]any{}
		case "Busy":
			return http.StatusServiceUnavailable, map[string]any{}
		case "Throttled":
			return http.StatusTooManyRequests, map[string]any{}
		case "Teapot":
			return http.StatusTeapot, map[string]any{}
		}
		return http.StatusOK, r
	}
	jobs := make([]v1.Job, 3*len(kinds))
	for i := range jobs {
		jobs[i] = tc2Job(i, kinds[i%len(kinds)])
	}
	tr, c := NewTransport(10*time.Second), newCoalescer()
	want := tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
		return tr.Process(ctx, s.URL, "", j)
	})
	got := tc2Together(t, c, tr, s.URL, v2.MaxBatchJobs, jobs)
	for i := range jobs {
		require.Equal(t, want[i], got[i], jobs[i].Input.Name)
	}
	calls, batched := s.count("/v2/process_batch")
	require.Equal(t, 1, calls)
	require.Equal(t, len(jobs), batched)
	_, single := s.count("/v2/process")
	require.Equal(t, len(jobs), single, "a refused job is not sent again")
	for _, j := range jobs {
		require.True(t, s.hashes[j.Input.InfoHash], "the full identifier is sent")
	}
	calls, _ = s.count("/v1/process")
	require.Zero(t, calls, "a v2 job never takes the v1 form")

	// A limit on one job is recognizable, as it is for a single request.
	out, err := tr.sendBatchV2(t.Context(), s.URL, "", []v1.Job{tc2Job(1, "Throttled"), tc2Job(2, "Busy")})
	require.NoError(t, err)
	require.True(t, IsRateLimited(out[0].Err))
	require.True(t, IsTransportUnavailable(out[1].Err))
	require.False(t, IsRateLimited(out[1].Err))
}

func TestV1AndV2JobsNeverShareABatch(t *testing.T) {
	s := newTC2Service(t) // checks the contract and processor of every job
	s.before = func(string, int) { time.Sleep(5 * time.Millisecond) }
	tr, c := NewTransport(10*time.Second), newCoalescer()
	next := make(chan v1.Job)
	go func() {
		defer close(next)
		for i := range 900 {
			next <- tcJob(i, "Completed")
			next <- tc2Job(i, "Completed")
			other := tc2Job(i, "Other")
			other.Processor.Version = "2.0.0" // both versions at one endpoint
			next <- other
		}
	}()
	var wg sync.WaitGroup
	for range 60 {
		wg.Go(func() {
			for j := range next {
				r, err := c.Process(t.Context(), tr, s.URL, "", j)
				if err != nil || r.Binding != j.Binding {
					t.Errorf("job %s: %v", j.JobID, err)
				}
			}
		})
	}
	wg.Wait()
	for contract, want := range map[string]int{"/v1": 900, "/v2": 1800} {
		_, single := s.count(contract + "/process")
		_, batched := s.count(contract + "/process_batch")
		require.Equal(t, want, single+batched, "every job is sent once")
		require.Greater(t, batched, want/2, contract)
	}
	require.LessOrEqual(t, s.highest("/v2/process_batch"), coalesceRequests, "also with two processors")
	require.LessOrEqual(t, s.highest("/v1/process_batch"), coalesceRequests)
	require.LessOrEqual(t, s.highest("single"), coalesceSingles)
	require.Greater(t, s.widest, 4)
	require.LessOrEqual(t, s.widest, v2.MaxBatchJobs)
}

func TestV2WithoutABatchCallLeavesV1Batches(t *testing.T) {
	for _, missing := range []string{"/v2/process_batch", "/v1/process_batch"} {
		s := newTC2Service(t)
		s.refuse = func(path string) int {
			if path == missing {
				return http.StatusNotFound
			}
			return 0
		}
		s.before = func(string, int) { time.Sleep(10 * time.Millisecond) }
		tr, c := NewTransport(10*time.Second), newCoalescer()
		var jobs []v1.Job
		for i := range 60 {
			jobs = append(jobs, tcJob(i, "Completed"), tc2Job(i, "Completed"))
		}
		for range 2 {
			for _, a := range tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
				return c.Process(ctx, tr, s.URL, "", j)
			}) {
				require.Empty(t, a.err)
			}
		}
		calls, _ := s.count(missing)
		require.Equal(t, 1, calls, "asked once, then remembered")
		_, single := s.count(strings.TrimSuffix(missing, "_batch"))
		require.Equal(t, 120, single)
		has := map[string]string{"/v2/process_batch": "/v1/process_batch", "/v1/process_batch": "/v2/process_batch"}[missing]
		_, batched := s.count(has)
		require.Greater(t, batched, 30, "the other contract still has batches")

		// The endpoint is remembered for every processor of the contract.
		require.Equal(t, missing == "/v2/process_batch", tr.sendsAlone(s.URL, v2.Contract))
		require.Equal(t, missing == "/v1/process_batch", tr.sendsAlone(s.URL, v1.Contract))
	}

	// The strict v1 form of an endpoint says nothing about its v2 batches.
	tr := NewTransport(time.Second)
	tr.strictEndpoints.Store("http://synthetic.invalid", time.Now().Add(time.Hour))
	require.True(t, tr.sendsAlone("http://synthetic.invalid", v1.Contract))
	require.False(t, tr.sendsAlone("http://synthetic.invalid", v2.Contract))
}

func TestV2BatchFailsClosedOnAnUnusableResponse(t *testing.T) {
	edit := func(change func(i int, r *v1.Result)) func(v1.BatchResponse, []v1.Job) any {
		return func(out v1.BatchResponse, jobs []v1.Job) any {
			for i, j := range jobs {
				r := result(j, "movie")
				change(i, &r)
				out.Results[i].Body, _ = json.Marshal(r)
			}
			return out
		}
	}
	for name, rewrite := range map[string]func(v1.BatchResponse, []v1.Job) any{
		"wrong order": func(out v1.BatchResponse, _ []v1.Job) any {
			out.Results[1], out.Results[2] = out.Results[2], out.Results[1]
			return out
		},
		"another job": edit(func(i int, r *v1.Result) { r.JobID = strings.Repeat("0", 64) }),
		"one unbound": edit(func(i int, r *v1.Result) {
			if i == 3 {
				r.Binding = v1.Binding{}
			}
		}),
		"another revision":  edit(func(i int, r *v1.Result) { r.InputRevision = strings.Repeat("0", 64) }),
		"another processor": edit(func(i int, r *v1.Result) { r.Processor.Version = "2.0.0" }),
		"v1 results":        edit(func(i int, r *v1.Result) { r.Contract = v1.Contract }),
		"null result": func(out v1.BatchResponse, _ []v1.Job) any {
			out.Results[0].Body = nil
			return out
		},
		"v1 envelope":        func(out v1.BatchResponse, _ []v1.Job) any { out.Contract = v1.Contract; return out },
		"envelope processor": func(out v1.BatchResponse, _ []v1.Job) any { out.Processor.Version = "2.0.0"; return out },
		"one missing":        func(out v1.BatchResponse, _ []v1.Job) any { out.Results = out.Results[1:]; return out },
		"one too many": func(out v1.BatchResponse, _ []v1.Job) any {
			out.Results = append(out.Results, out.Results[0])
			return out
		},
		"unknown field": func(out v1.BatchResponse, _ []v1.Job) any {
			return map[string]any{"contract": out.Contract, "processor": out.Processor, "results": out.Results, "synthetic": 1}
		},
		"no object": func(v1.BatchResponse, []v1.Job) any { return "synthetic" },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTC2Service(t)
			s.rewrite = rewrite
			tr, c := NewTransport(10*time.Second), newCoalescer()
			jobs := tc2Jobs(6)
			for i, a := range tc2Together(t, c, tr, s.URL, v2.MaxBatchJobs, jobs) {
				require.NotEmpty(t, a.err, i)
			}
			calls, _ := s.count("/v2/process")
			require.Zero(t, calls, "nothing is sent again by itself")
			// The next attempts go out one by one and are checked as before.
			for _, a := range tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
				return c.Process(ctx, tr, s.URL, "", j)
			}) {
				require.Empty(t, a.err)
			}
			calls, _ = s.count("/v2/process_batch")
			require.Equal(t, 1, calls)
		})
	}
}

func TestV2BatchFailureSendsNoWaveOfSingleRequests(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Parallel()
			s := newTC2Service(t)
			tr := NewTransport(2 * time.Second) // quick is 500 ms
			c := newCoalescer()
			jobs := tc2Jobs(40)
			q := tc2Queue(c, tr, s.URL, jobs[0])
			failing := make(chan struct{})
			s.hang = func(w http.ResponseWriter, r *http.Request, path string) bool {
				if status == 0 {
					<-r.Context().Done() // the client times out
					return true
				}
				<-failing
				w.WriteHeader(status)
				return true
			}
			c.mu.Lock()
			q.proven, q.limit = true, 8
			c.mu.Unlock()
			var wg sync.WaitGroup
			send := func(jobs []v1.Job) {
				for _, j := range jobs {
					wg.Go(func() {
						_, err := c.Process(t.Context(), tr, s.URL, "", j)
						require.True(t, IsTransportUnavailable(err))
						require.Equal(t, status == http.StatusTooManyRequests, IsRateLimited(err))
					})
				}
			}
			waiting := func(calls, jobs int) {
				require.Eventually(t, func() bool {
					n, _ := s.count("/v2/process_batch")
					c.mu.Lock()
					defer c.mu.Unlock()
					return n == calls && len(q.waiting) == jobs
				}, 5*time.Second, time.Millisecond)
			}
			send(jobs[:1])
			waiting(1, 0)
			send(jobs[1:2])
			waiting(2, 0)
			if status == 0 {
				time.Sleep(1700 * time.Millisecond) // so that the others still wait when the calls time out
			}
			send(jobs[2:])
			if status != 0 {
				waiting(2, 38)
				close(failing)
			}
			wg.Wait()
			calls, _ := s.count("/v2/process_batch")
			require.Equal(t, 2, calls, "the waiting jobs send nothing")
			calls, _ = s.count("/v2/process")
			require.Zero(t, calls)
			require.Equal(t, status == http.StatusTooManyRequests, q.proven, "a limit is no reason for single requests")
		})
	}
}

func TestV2BatchRefusedAsAWholeGoesOutOneByOne(t *testing.T) {
	s := newTC2Service(t)
	s.refuse = func(path string) int {
		if path == "/v2/process_batch" {
			return http.StatusBadRequest
		}
		return 0
	}
	tr, c := NewTransport(10*time.Second), newCoalescer()
	jobs := tc2Jobs(12)
	for i, a := range tc2Together(t, c, tr, s.URL, v2.MaxBatchJobs, jobs) {
		require.Empty(t, a.err)
		require.Equal(t, jobs[i].Binding, a.result.Binding)
	}
	calls, _ := s.count("/v2/process_batch")
	require.Equal(t, 1, calls)
	calls, _ = s.count("/v2/process")
	require.Equal(t, 12, calls)
	require.False(t, tr.sendsAlone(s.URL, v2.Contract), "a refusal is not a missing endpoint")
}

func tc2Until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("never happened: " + what)
			return
		}
	}
}

// tc2Idle checks that nothing is left of the calls of a coalescer.
func tc2Idle(t *testing.T, c *coalescer) {
	t.Helper()
	tc2Until(t, "all batch calls end", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !slices.ContainsFunc(c.all(), func(q *coalesceQueue) bool { return q.batches > 0 })
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, q := range c.all() {
		require.Zero(t, q.users)
		require.Zero(t, q.alone)
		require.Empty(t, q.waiting)
		require.Empty(t, q.slots)
		require.False(t, q.probing)
	}
}

// The first jobs after a start arrive together, before it is known whether the
// endpoint has a batch call.
func TestColdStartHoldsJobsBehindTheProbe(t *testing.T) {
	const wave = 32
	for status, want := range map[int]struct{ failed, single, batches int }{
		http.StatusOK:                 {failed: 0, single: 1},
		http.StatusNotFound:           {failed: 0, single: wave, batches: 1},
		http.StatusTooManyRequests:    {failed: wave - 1, single: 1, batches: 1},
		http.StatusServiceUnavailable: {failed: 1, single: wave - 1, batches: 1},
	} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			s := newTC2Service(t)
			tr, c := NewTransport(10*time.Second), newCoalescer()
			jobs := tc2Jobs(wave)
			q := tc2Queue(c, tr, s.URL, jobs[0])
			held := make(chan struct{})
			s.before = func(string, int) {
				<-held
				time.Sleep(10 * time.Millisecond)
			}
			s.refuse = func(path string) int {
				if path == "/v2/process_batch" && status != http.StatusOK {
					return status
				}
				return 0
			}
			go func() {
				defer close(held)
				tc2Until(t, "the others wait", func() bool {
					c.mu.Lock()
					waiting := len(q.waiting)
					c.mu.Unlock()
					return waiting == wave-2 && s.underWay("all") == 2
				})
				calls, probed := s.count("/v2/process_batch")
				if calls != 1 || probed != 1 {
					t.Errorf("%d probes with %d jobs", calls, probed)
				}
			}()
			var failed atomic.Int32
			tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
				r, err := c.Process(ctx, tr, s.URL, "", j)
				if err != nil {
					failed.Add(1)
					if !IsTransportUnavailable(err) || IsRateLimited(err) != (status == http.StatusTooManyRequests) {
						t.Errorf("error %v", err)
					}
				} else if r.Binding != j.Binding {
					t.Error("another binding")
				}
				return r, err
			})
			require.EqualValues(t, want.failed, failed.Load())
			calls, batched := s.count("/v2/process_batch")
			_, single := s.count("/v2/process")
			require.Equal(t, want.single, single)
			if status == http.StatusOK {
				require.Equal(t, wave-1, batched, "every job is sent once")
			} else {
				require.Equal(t, want.batches, calls)
			}
			require.LessOrEqual(t, s.highest("single"), coalesceSingles)
			require.LessOrEqual(t, s.highest("all"), coalesceSingles+coalesceRequests)
			if want.single > coalesceSingles {
				require.Equal(t, coalesceSingles, s.highest("single"), "single requests still run at the same time")
			}
			tc2Idle(t, c)
		})
	}
}

func TestJobsBehindASlowProbeTakeASlotOrABatch(t *testing.T) {
	s := newTC2Service(t)
	tr, c := NewTransport(2*time.Second), newCoalescer() // quick is 500 ms
	jobs := tc2Jobs(32)
	q := tc2Queue(c, tr, s.URL, jobs[0])
	probed := make(chan struct{})
	release := sync.OnceFunc(func() { close(probed) })
	t.Cleanup(release) // the server only closes without open requests
	s.before = func(path string, _ int) {
		if calls, _ := s.count("/v2/process_batch"); path == "/v2/process_batch" && calls == 1 {
			tc2Until(t, "all slots are taken", func() bool { return s.underWay("single") == coalesceSingles })
			time.Sleep(50 * time.Millisecond) // more would show up now
			release()
		}
		<-probed
		if path == "/v2/process" {
			// Wait for the probe response to reach the queue. Otherwise the
			// singles can win every slot before any batch is eligible.
			tc2Until(t, "batch support is recorded", func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				return q.proven
			})
		}
	}
	for i, a := range tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
		return c.Process(ctx, tr, s.URL, "", j)
	}) {
		require.Empty(t, a.err)
		require.Equal(t, jobs[i].Binding, a.result.Binding)
	}
	_, single := s.count("/v2/process")
	_, batched := s.count("/v2/process_batch")
	require.Equal(t, 32, single+batched, "every job is sent once")
	require.Greater(t, batched, 1, "jobs without a slot still get into a batch")
	require.Equal(t, coalesceSingles, s.highest("single"))
	require.LessOrEqual(t, s.highest("all"), coalesceSingles+coalesceRequests)
	tc2Idle(t, c)
}

func TestBothContractsShareTheSingleRequestsOfAnEndpoint(t *testing.T) {
	s := newTC2Service(t)
	s.before = func(string, int) { time.Sleep(10 * time.Millisecond) }
	s.refuse = func(path string) int {
		if strings.HasSuffix(path, "_batch") {
			return http.StatusNotFound
		}
		return 0
	}
	tr, c := NewTransport(10*time.Second), newCoalescer()
	var jobs []v1.Job
	for i := range 32 {
		jobs = append(jobs, tcJob(i, "Completed"), tc2Job(i, "Completed"))
	}
	for i, a := range tcAll(t.Context(), jobs, func(ctx context.Context, j v1.Job) (v1.Result, error) {
		return c.Process(ctx, tr, s.URL+strings.Repeat("/", int(j.JobID[0])%2), "", j)
	}) {
		require.Empty(t, a.err)
		require.Equal(t, jobs[i].Binding, a.result.Binding)
	}
	require.Equal(t, coalesceSingles, s.highest("single"))
	require.LessOrEqual(t, s.highest("all"), coalesceSingles+2*coalesceRequests)
	tc2Idle(t, c)
}

func TestWaitingJobsKeepTheirDeadlines(t *testing.T) {
	s := newTC2Service(t)
	held := make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	t.Cleanup(release) // the server only closes without open requests
	s.before = func(string, int) { <-held }
	tr, c := NewTransport(10*time.Second), newCoalescer()
	expire := func(j v1.Job) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := c.Process(ctx, tr, s.URL, "", j)
		require.ErrorIs(t, err, errTransportFailed)
		require.Less(t, time.Since(start), 900*time.Millisecond)
	}
	var wg sync.WaitGroup
	send := func(j v1.Job) {
		wg.Go(func() {
			if _, err := c.Process(t.Context(), tr, s.URL, "", j); err != nil {
				t.Errorf("job %s: %v", j.JobID, err)
			}
		})
	}
	total := func() int {
		all := 0
		for _, path := range []string{"/v1/process", "/v2/process", "/v1/process_batch", "/v2/process_batch"} {
			calls, _ := s.count(path)
			all += calls
		}
		return all
	}
	send(tc2Job(0, "Completed"))
	tc2Until(t, "the first request", func() bool { return total() == 1 })
	send(tc2Job(1, "Completed"))
	tc2Until(t, "the probe", func() bool { return total() == 2 })
	expire(tc2Job(2, "Behind")) // waits for the probe

	// A processor of its own has its own probe, but the two batch calls of the
	// contract are taken.
	q := tc2Queue(c, tr, s.URL, tc2Job(1, "Completed"))
	c.mu.Lock()
	q.batches++
	c.mu.Unlock()
	other := func(n int) v1.Job {
		j := tc2Job(n, "Other")
		j.Processor.Version = "2.0.0"
		return j
	}
	send(other(3))
	tc2Until(t, "the other processor", func() bool { return total() == 3 })
	expire(other(4))
	require.False(t, tc2Queue(c, tr, s.URL, other(4)).probing, "a later job may still probe")
	c.mu.Lock()
	q.batches--
	c.mu.Unlock()

	// Take the remaining slots.
	oq := tc2Queue(c, tr, s.URL, other(5))
	for i := 2; i < coalesceSingles; i++ {
		oq.slots <- struct{}{}
	}
	expire(tcJob(6, "Slotless")) // of the other contract
	require.Equal(t, 3, total(), "an expired job sends nothing")
	for i := 2; i < coalesceSingles; i++ {
		<-oq.slots
	}
	release()
	wg.Wait()
	tc2Idle(t, c)
	send(tcJob(7, "Completed"))
	wg.Wait()
	require.Equal(t, 4, total())
}

func TestCoalescerForgetsIdleQueues(t *testing.T) {
	s := newTC2Service(t)
	tr, c := NewTransport(10*time.Second), newCoalescer()
	artifact := func(n int) v1.Job {
		j := tc2Job(n, "Completed")
		j.Processor.ArtifactDigest = digest([]any{"synthetic-artifact", n})
		return j
	}
	busy := tc2Queue(c, tr, s.URL, artifact(0))
	c.mu.Lock()
	busy.users++
	c.mu.Unlock()
	busy.slots <- struct{}{}
	for n := 1; n <= 5*coalesceQueues; n++ {
		_, err := c.Process(t.Context(), tr, s.URL, "", artifact(n))
		require.NoError(t, err)
		require.LessOrEqual(t, len(c.all()), coalesceQueues)
	}
	last := tc2Queue(c, tr, s.URL, artifact(5*coalesceQueues))
	require.False(t, last.used.IsZero(), "the latest queue is kept")
	require.Same(t, busy, tc2Queue(c, tr, s.URL, artifact(0)), "a queue in use is kept")
	require.Len(t, last.slots, 1, "all artifacts share the slots of the endpoint")
	require.NotEqual(t, busy.slots, tc2Queue(c, tr, "http://synthetic.invalid", artifact(0)).slots)
}
