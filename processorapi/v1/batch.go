package v1

import (
	"encoding/json"
	"errors"
)

// MaxBatchJobs caps the number of jobs sent in a single /v1/process_batch request.
const MaxBatchJobs = 32

// MaxBatchBody caps serialized request and response payloads for /v1/process_batch.
const MaxBatchBody = 4 * 1024 * 1024

// BatchRequest wraps 1..32 independent v1 processor jobs for amortized inference.
type BatchRequest struct {
	Contract string `json:"contract"`
	Jobs     []Job  `json:"jobs"`
}

// BatchItemResult carries the HTTP-equivalent per-item status and raw JSON body.
type BatchItemResult struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

// BatchResponse is the envelope returned by POST /v1/process_batch.
type BatchResponse struct {
	Contract  string            `json:"contract"`
	Processor Identity          `json:"processor"`
	Results   []BatchItemResult `json:"results"`
}

// Validate checks batch response framing and item cardinality.
func (r BatchResponse) Validate(expectedJobs int) error {
	if r.Contract != Contract {
		return errors.New("incompatible_batch_contract")
	}
	if err := r.Processor.Validate(); err != nil {
		return err
	}
	if len(r.Results) != expectedJobs {
		return errors.New("batch_result_count_mismatch")
	}
	return nil
}
