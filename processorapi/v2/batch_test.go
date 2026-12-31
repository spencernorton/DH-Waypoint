package v2

import (
	"encoding/json"
	"strings"
	"testing"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

func TestBatchHasTheV1EnvelopeUnderTheV2Contract(t *testing.T) {
	id := Identity{ID: "synthetic-batch", Version: "1.0.0", ModelVersion: "none", PolicyVersion: "1", ArtifactDigest: "none"}
	jobs := []v1.Job{
		{Binding: v1.Binding{Contract: Contract, JobID: strings.Repeat("1", 64), Processor: id}},
		{Binding: v1.Binding{Contract: Contract, JobID: strings.Repeat("2", 64), Processor: id}},
	}
	raw, err := json.Marshal(BatchRequest{Contract: Contract, Jobs: jobs})
	require.NoError(t, err)
	same, err := json.Marshal(v1.BatchRequest{Contract: Contract, Jobs: jobs})
	require.NoError(t, err)
	require.JSONEq(t, string(same), string(raw))

	var good BatchResponse
	processor, err := json.Marshal(id)
	require.NoError(t, err)
	require.NoError(t, v1.Decode([]byte(`{"contract":"`+Contract+`","processor":`+string(processor)+`,"results":[{"status":200,"body":{}},{"status":400,"body":null}]}`), &good))
	require.NoError(t, good.Validate(jobs))
	require.Error(t, good.Validate(jobs[:1]), "one result for each job")
	require.Error(t, v1.BatchResponse(good).Validate(2), "v1 never accepts a v2 batch")

	for name, change := range map[string]func(*BatchResponse, []v1.Job){
		"v1 envelope":        func(r *BatchResponse, _ []v1.Job) { r.Contract = v1.Contract },
		"no contract":        func(r *BatchResponse, _ []v1.Job) { r.Contract = "" },
		"no processor":       func(r *BatchResponse, _ []v1.Job) { r.Processor = Identity{} },
		"another version":    func(r *BatchResponse, _ []v1.Job) { r.Processor.Version = "2.0.0" },
		"another capability": func(r *BatchResponse, _ []v1.Job) { r.Processor.CapabilityDigests.CoreDigest = strings.Repeat("a", 64) },
		"no results":         func(r *BatchResponse, _ []v1.Job) { r.Results = nil },
		"a v1 job":           func(_ *BatchResponse, j []v1.Job) { j[1].Contract = v1.Contract },
		"mixed processors":   func(_ *BatchResponse, j []v1.Job) { j[1].Processor.ID = "synthetic-other" },
	} {
		r, j := good, append([]v1.Job{}, jobs...)
		change(&r, j)
		require.Error(t, r.Validate(j), name)
	}
}
