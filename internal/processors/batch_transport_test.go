package processors

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	v2 "github.com/spencernorton/DH-Waypoint/processorapi/v2"
	"github.com/stretchr/testify/require"
)

func testBatchJob(jobSuffix string, id v1.Identity) v1.Job {
	dig := strings.Repeat(jobSuffix, 64)
	fc := int64(1)
	return v1.Job{
		Binding: v1.Binding{
			Contract:            v1.Contract,
			JobID:               dig,
			InputRevision:       dig,
			PipelineRevision:    dig,
			ConfigurationDigest: dig,
			Processor:           id,
			Stage:               v1.Classify,
		},
		Capabilities:  []v1.Stage{v1.Classify, v1.Policy},
		Configuration: json.RawMessage(`{}`),
		Deadline:      time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339),
		Input: v1.Input{
			InfoHash:      strings.Repeat(jobSuffix, 40),
			Name:          "Synthetic.Movie.2025.1080p.mkv",
			Size:          1_000_000_000,
			FilesComplete: true,
			FileCount:     &fc,
			Files:         []v1.File{{Path: "Synthetic.Movie.2025.1080p.mkv", Size: 1_000_000_000}},
			Deterministic: v1.Deterministic{
				ProcessingOutcome: "completed",
				MatchingOutcome:   "not_attempted",
			},
		},
	}
}

func TestProcessBatchNativeAnd404Fallback(t *testing.T) {
	id := v1.Identity{
		ID:             "synthetic-batch",
		Version:        "4.1.0",
		ModelVersion:   "v4",
		PolicyVersion:  "p4",
		ArtifactDigest: strings.Repeat("a", 64),
		CapabilityDigests: v1.CapabilityDigests{
			SafetyDigest: "aaaaaaaaaaaaaaaaaaaaaaaa",
			PolicyDigest: "bbbbbbbbbbbbbbbbbbbbbbbb",
			CoreDigest:   "cccccccccccccccccccccccc",
			MMGLDigest:   "dddddddddddddddddddddddd",
		},
	}

	var batchCalls, singleCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/process_batch":
			batchCalls.Add(1)
			var req v1.BatchRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			items := make([]v1.BatchItemResult, len(req.Jobs))
			for i, j := range req.Jobs {
				res := v1.Result{
					Binding:  j.Binding,
					Outcome:  v1.Completed,
					Proposal: &v1.Proposal{ContentType: "movie"},
				}
				raw, err := json.Marshal(res)
				require.NoError(t, err)
				items[i] = v1.BatchItemResult{Status: http.StatusOK, Body: raw}
			}
			_ = json.NewEncoder(w).Encode(v1.BatchResponse{
				Contract:  v1.Contract,
				Processor: id,
				Results:   items,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tr := NewTransport(5 * time.Second)
	jobs := []v1.Job{testBatchJob("1", id), testBatchJob("2", id)}
	out, err := tr.ProcessBatch(context.Background(), srv.URL, "", jobs)
	require.NoError(t, err)
	require.Len(t, out, 2)
	require.Equal(t, int32(1), batchCalls.Load())
	for _, o := range out {
		require.NoError(t, o.Err)
		require.Equal(t, v1.Completed, o.Result.Outcome)
		require.Equal(t, "movie", o.Result.Proposal.ContentType)
	}

	// Fallback server without /v1/process_batch (404 -> sequential /v1/process, cached)
	legacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/process_batch" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
			return
		}
		singleCalls.Add(1)
		var j v1.Job
		require.NoError(t, json.NewDecoder(r.Body).Decode(&j))
		_ = json.NewEncoder(w).Encode(v1.Result{
			Binding:  j.Binding,
			Outcome:  v1.Completed,
			Proposal: &v1.Proposal{ContentType: "tv_show"},
		})
	}))
	defer legacySrv.Close()

	out2, err := tr.ProcessBatch(context.Background(), legacySrv.URL, "", jobs)
	require.NoError(t, err)
	require.Len(t, out2, 2)
	require.Equal(t, int32(2), singleCalls.Load())
	for _, o := range out2 {
		require.NoError(t, o.Err)
		require.Equal(t, "tv_show", o.Result.Proposal.ContentType)
	}
}

func TestProcessBatchSendsV2JobsOneByOne(t *testing.T) {
	id := v1.Identity{ID: "synthetic-batch", Version: "4.1.0", ModelVersion: "v4", PolicyVersion: "p4", ArtifactDigest: strings.Repeat("a", 64)}
	var batched, single []string
	unavailable := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		answer := func(j v1.Job) v1.Result {
			return v1.Result{Binding: j.Binding, Outcome: v1.Completed, Proposal: &v1.Proposal{ContentType: "movie"}}
		}
		switch r.URL.Path {
		case "/v1/process_batch":
			if unavailable {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			var req v1.BatchRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			items := make([]v1.BatchItemResult, len(req.Jobs))
			for i, j := range req.Jobs {
				batched = append(batched, j.Input.InfoHash)
				raw, err := json.Marshal(answer(j))
				require.NoError(t, err)
				items[i] = v1.BatchItemResult{Status: http.StatusOK, Body: raw}
			}
			_ = json.NewEncoder(w).Encode(v1.BatchResponse{Contract: v1.Contract, Processor: id, Results: items})
		case "/v2/process":
			var j v1.Job
			require.NoError(t, json.NewDecoder(r.Body).Decode(&j))
			single = append(single, j.Input.InfoHash)
			_ = json.NewEncoder(w).Encode(answer(j))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	v2Job := testBatchJob("3", id)
	v2Job.Contract = v2.Contract
	v2Job.Input.InfoHash = strings.Repeat("c", 64)
	wrong := testBatchJob("4", id)
	wrong.Input.InfoHash = strings.Repeat("d", 64) // a v2 hash under the v1 contract
	jobs := []v1.Job{testBatchJob("1", id), v2Job, testBatchJob("2", id), wrong}
	out, err := NewTransport(5*time.Second).ProcessBatch(context.Background(), srv.URL, "", jobs)
	require.NoError(t, err)
	require.Len(t, out, 4)
	for i, o := range out[:3] {
		require.NoError(t, o.Err)
		require.Equal(t, jobs[i].Binding, o.Result.Binding)
	}
	require.Error(t, out[3].Err)
	require.Equal(t, []string{jobs[0].Input.InfoHash, jobs[2].Input.InfoHash}, batched)
	require.Equal(t, []string{v2Job.Input.InfoHash}, single)

	// If the batch fails, the v2 result is kept and only the v1 jobs are tried again.
	unavailable = true
	out, err = NewTransport(5*time.Second).ProcessBatch(context.Background(), srv.URL, "", jobs[:3])
	require.NoError(t, err)
	require.Error(t, out[0].Err)
	require.NoError(t, out[1].Err)
	require.Equal(t, v1.Completed, out[1].Result.Outcome)
	require.Error(t, out[2].Err)
	_, err = NewTransport(5*time.Second).ProcessBatch(context.Background(), srv.URL, "", []v1.Job{jobs[0], jobs[2]})
	require.Error(t, err)
}

func TestSequentialFallbackHonorsRateLimit(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/process_batch" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	tr := NewTransport(time.Second)
	job := syntheticMultiCapJob("test-review", "1.0.0")
	jobs := []v1.Job{job, job, job, job}
	for want := int32(1); want <= 2; want++ {
		outcomes, err := tr.ProcessBatch(t.Context(), server.URL, "", jobs)
		require.NoError(t, err)
		require.Len(t, outcomes, len(jobs))
		for _, out := range outcomes {
			require.True(t, IsRateLimited(out.Err), "%v", out.Err)
		}
		require.Equal(t, want, calls.Load(), "one request before backing off, including cached fallback")
	}
}
