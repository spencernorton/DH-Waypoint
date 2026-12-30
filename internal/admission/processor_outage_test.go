package admission

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/processors"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

type httpAdmissionProcessor struct {
	target ProcessorTarget
	tr     *processors.Transport
}

func (s httpAdmissionProcessor) ActiveProcessor(context.Context) (ProcessorTarget, error) {
	return s.target, nil
}
func (s httpAdmissionProcessor) ProcessBatch(ctx context.Context, target ProcessorTarget, jobs []v1.Job) ([]processors.BatchOutcome, error) {
	return s.tr.ProcessBatch(ctx, target.Endpoint, "", jobs)
}
func (s httpAdmissionProcessor) processorOffline(ctx context.Context, target ProcessorTarget) bool {
	return checkOffline(ctx, s.tr, target)
}

func TestReadyProcessorIsolatesOneFailingRelease(t *testing.T) {
	for _, failure := range []string{"disconnect", "unavailable", "timeout", "server", "shortread", "crash"} {
		t.Run(failure, func(t *testing.T) {
			id := v1.Identity{ID: "test-review", Version: "1.0.0", ModelVersion: "none", PolicyVersion: "1", ArtifactDigest: "none"}
			var healthy, probes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/v1/status" {
					probes.Add(1)
					if failure == "crash" {
						http.Error(w, "restarting", http.StatusServiceUnavailable)
						return
					}
					_ = json.NewEncoder(w).Encode(v1.ServiceStatus{Contract: v1.Contract, Processor: id, State: "ready", InstanceID: "synthetic"})
					return
				}
				var jobs []v1.Job
				if r.URL.Path == "/v1/process_batch" {
					var req v1.BatchRequest
					if json.NewDecoder(r.Body).Decode(&req) != nil {
						t.Error("invalid batch")
						return
					}
					jobs = req.Jobs
				} else {
					var job v1.Job
					if json.NewDecoder(r.Body).Decode(&job) != nil {
						t.Error("invalid request")
						return
					}
					jobs = []v1.Job{job}
				}
				for _, j := range jobs {
					if strings.Contains(j.Input.Name, "Fault") {
						switch failure {
						case "server":
							w.WriteHeader(http.StatusInternalServerError)
						case "shortread":
							w.Header().Set("Content-Length", "50")
							_, _ = w.Write([]byte("{"))
						case "disconnect":
							panic(http.ErrAbortHandler)
						case "timeout":
							<-r.Context().Done()
						default:
							w.WriteHeader(http.StatusServiceUnavailable)
						}
						return
					}
				}
				resp := v1.BatchResponse{Contract: v1.Contract, Processor: id}
				for _, j := range jobs {
					healthy.Add(1)
					body, _ := json.Marshal(v1.Result{Binding: j.Binding, Outcome: v1.Abstained, Reasons: []string{"synthetic"}, Evidence: []v1.Evidence{}})
					if len(jobs) == 1 {
						_, _ = w.Write(body)
						return
					}
					resp.Results = append(resp.Results, v1.BatchItemResult{Status: 200, Body: body})
				}
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer srv.Close()
			proc := httpAdmissionProcessor{target: ProcessorTarget{ID: id.ID, Identity: id, Endpoint: srv.URL}, tr: processors.NewTransport(500 * time.Millisecond)}
			cfg := NewDefaultConfig()
			cfg.Mode, cfg.Workers, cfg.QueueCapacity, cfg.BatchSize = ModeMappedOnly, 1, 2, 2
			p := NewPipeline(PipelineParams{Config: cfg, Processor: proc, Metrics: NewMetrics()})
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			p.Start(ctx)
			defer p.Stop()
			for i := range 40 {
				name := "Synthetic.Orbit.2025.1080p.mkv"
				if i == 0 {
					name = "Synthetic.Fault.2025.1080p.mkv"
				}
				require.True(t, p.Submit(ctx, IngestItem{Validated: makeValidatedTorrent(uint64(i+1), name, false, nil, 900000000)}))
			}
			require.Eventually(t, func() bool { return healthy.Load() == 39 }, 3*time.Second, 10*time.Millisecond)
			p.Stop()
			if failure == "crash" {
				require.Equal(t, int32(3), probes.Load())
			} else {
				require.Equal(t, int32(2), probes.Load())
			}
			require.Len(t, p.retries, 1)
			require.Contains(t, p.retries[0].Validated.Info.BestName(), "Fault")
		})
	}
}

func TestUnavailableStatusHoldsWholeBatchWithoutSplitting(t *testing.T) {
	id := v1.Identity{ID: "test-review", Version: "1.0.0", ModelVersion: "none", PolicyVersion: "1", ArtifactDigest: "none"}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "synthetic outage", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	proc := httpAdmissionProcessor{target: ProcessorTarget{ID: id.ID, Identity: id, Endpoint: srv.URL}, tr: processors.NewTransport(time.Second)}
	p := NewPipeline(PipelineParams{Config: NewDefaultConfig(), Processor: proc, Metrics: NewMetrics()})
	batch := make([]IngestItem, 8)
	for i := range batch {
		batch[i].Validated = makeValidatedTorrent(uint64(i+1), "Synthetic.Orbit.2025.1080p.mkv", false, nil, 900000000)
	}
	var round workerRound
	p.processBatch(t.Context(), batch, &round)
	require.True(t, round.pause)
	require.Equal(t, int32(2), calls.Load(), "one inference and one independent status check")
	require.Len(t, round.held, len(batch))
	require.Empty(t, p.retries)
}

// The status handler can remain healthy even when all inference is down.
// A request and its two halves failing must not fan out into per-item retries.
func TestInferenceUnavailableDespiteReadyStatus(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		code                    int
		failures, total, probes int32
	}{
		{"backend down", http.StatusServiceUnavailable, 3, 5, 3},
		{"rate limited", http.StatusTooManyRequests, 1, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := v1.Identity{ID: "test-review", Version: "1.0.0", ModelVersion: "none", PolicyVersion: "1", ArtifactDigest: "none"}
			var calls, probes, answered atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/v1/status" {
					probes.Add(1)
					_ = json.NewEncoder(w).Encode(v1.ServiceStatus{Contract: v1.Contract, Processor: id, State: "ready", InstanceID: "synthetic"})
					return
				}
				if calls.Add(1) <= tc.failures {
					w.WriteHeader(tc.code)
					return
				}
				if r.URL.Path != "/v1/process_batch" {
					var job v1.Job
					if err := json.NewDecoder(r.Body).Decode(&job); err != nil {
						t.Error(err)
						return
					}
					answered.Add(1)
					_ = json.NewEncoder(w).Encode(v1.Result{Binding: job.Binding, Outcome: v1.Abstained, Reasons: []string{"synthetic"}, Evidence: []v1.Evidence{}})
					return
				}
				var req v1.BatchRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				resp := v1.BatchResponse{Contract: v1.Contract, Processor: id}
				for _, job := range req.Jobs {
					answered.Add(1)
					body, _ := json.Marshal(v1.Result{Binding: job.Binding, Outcome: v1.Abstained, Reasons: []string{"synthetic"}, Evidence: []v1.Evidence{}})
					resp.Results = append(resp.Results, v1.BatchItemResult{Status: 200, Body: body})
				}
				_ = json.NewEncoder(w).Encode(resp)
			}))
			defer srv.Close()
			proc := httpAdmissionProcessor{target: ProcessorTarget{ID: id.ID, Identity: id, Endpoint: srv.URL}, tr: processors.NewTransport(time.Second)}
			p := NewPipeline(PipelineParams{Config: NewDefaultConfig(), Processor: proc, Metrics: NewMetrics()})
			batch := make([]IngestItem, 8)
			for i := range batch {
				batch[i].Validated = makeValidatedTorrent(uint64(i+1), "Synthetic.Orbit.2025.1080p.mkv", false, nil, 900000000)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			start := time.Now()
			p.processWorkerBatch(ctx, batch)
			require.NoError(t, ctx.Err())
			require.GreaterOrEqual(t, time.Since(start), time.Second)
			require.Equal(t, tc.total, calls.Load())
			require.Equal(t, tc.probes, probes.Load())
			require.Equal(t, int32(len(batch)), answered.Load())
			require.Empty(t, p.retries)
		})
	}
}
