package v2

import (
	"errors"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
)

// MaxBatchJobs and MaxBatchBody bound /v2/process_batch as they do
// /v1/process_batch.
const MaxBatchJobs = v1.MaxBatchJobs
const MaxBatchBody = v1.MaxBatchBody

// BatchRequest is the body of POST /v2/process_batch: the v1 envelope with the
// v2 contract on the envelope and on each of its 1..32 jobs. All jobs are for
// the same processor identity.
type BatchRequest v1.BatchRequest

// BatchItemResult has the status and body that /v2/process would answer, but
// its result has to state its full binding.
type BatchItemResult = v1.BatchItemResult

// BatchResponse answers the jobs of a BatchRequest in their order.
type BatchResponse v1.BatchResponse

// Validate checks the envelope against the jobs of the request. The items need
// a check of their own.
func (r BatchResponse) Validate(jobs []v1.Job) error {
	if r.Contract != Contract {
		return errors.New("incompatible_batch_contract")
	}
	if err := r.Processor.Validate(); err != nil {
		return err
	}
	if len(r.Results) != len(jobs) {
		return errors.New("batch_result_count_mismatch")
	}
	for _, j := range jobs {
		if j.Contract != Contract {
			return errors.New("incompatible_batch_contract")
		}
		if r.Processor != j.Processor {
			return errors.New("batch_processor_mismatch")
		}
	}
	return nil
}
