package admission

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
)

// RegistryProcessorCaller resolves the active pinned publication processor
// from processors.Store (cached 10s) and dispatches micro-batches via
// processors.Transport.ProcessBatch.
type RegistryProcessorCaller struct {
	store     *processors.Store
	serving   serving.Config
	mu        sync.Mutex
	cached    *ProcessorTarget
	expiresAt time.Time
}

func NewRegistryProcessorCaller(store *processors.Store, servingCfg serving.Config) *RegistryProcessorCaller {
	return &RegistryProcessorCaller{
		store:   store,
		serving: servingCfg,
	}
}

func (c *RegistryProcessorCaller) ActiveProcessor(ctx context.Context) (ProcessorTarget, error) {
	if c == nil || c.store == nil {
		return ProcessorTarget{}, errors.New("processor_store_unavailable")
	}
	c.mu.Lock()
	if c.cached != nil && time.Now().Before(c.expiresAt) {
		out := *c.cached
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	entries, err := c.store.Entries(ctx)
	if err != nil {
		return ProcessorTarget{}, err
	}

	var selected *processors.Entry
	for i := range entries {
		e := &entries[i]
		if e.State != "active" || e.Mode != "apply" {
			continue
		}
		if e.Driver != "" && e.Driver != v1.DriverHTTP {
			continue
		}
		if c.serving.RequiredProcessor != "" && e.ID != c.serving.RequiredProcessor {
			continue
		}
		if c.serving.RequiredProcessorArtifactDigest != "" &&
			e.Manifest.Processor.ArtifactDigest != c.serving.RequiredProcessorArtifactDigest {
			continue
		}
		if !slices.Contains(e.Manifest.Capabilities, v1.Policy) {
			continue
		}
		if selected == nil || e.Priority < selected.Priority {
			selected = e
		}
	}
	if selected == nil {
		return ProcessorTarget{}, errors.New("no_active_pinned_processor")
	}

	t := ProcessorTarget{
		ID:                  selected.ID,
		Endpoint:            selected.Endpoint,
		AuthEnv:             selected.AuthEnv,
		Contract:            selected.Manifest.Contract,
		Identity:            selected.Manifest.Processor,
		Capabilities:        slices.Clone(selected.Manifest.Capabilities),
		Features:            slices.Clone(selected.Manifest.Features),
		Configuration:       selected.Configuration,
		ExecutionGeneration: selected.ExecutionGeneration,
		SafetyGeneration:    selected.SafetyGeneration,
		PolicyGeneration:    selected.PolicyGeneration,
		CoreGeneration:      selected.CoreGeneration,
		MMGLGeneration:      selected.MMGLGeneration,
	}
	if t.SafetyGeneration <= 0 {
		t.SafetyGeneration = t.ExecutionGeneration
	}
	if t.PolicyGeneration <= 0 {
		t.PolicyGeneration = t.ExecutionGeneration
	}
	if t.CoreGeneration <= 0 {
		t.CoreGeneration = t.ExecutionGeneration
	}
	if t.MMGLGeneration <= 0 {
		t.MMGLGeneration = t.ExecutionGeneration
	}

	c.mu.Lock()
	c.cached = &t
	c.expiresAt = time.Now().Add(10 * time.Second)
	c.mu.Unlock()
	return t, nil
}

func (c *RegistryProcessorCaller) ProcessBatch(ctx context.Context, target ProcessorTarget, jobs []v1.Job) ([]processors.BatchOutcome, error) {
	if c == nil || c.store == nil || c.store.Transport() == nil {
		return nil, errors.New("processor_transport_unavailable")
	}
	return c.store.Transport().ProcessBatch(ctx, target.Endpoint, target.AuthEnv, jobs)
}

// A failed inference request alone cannot distinguish an outage from
// one input that consistently breaks the processor.
func (c *RegistryProcessorCaller) processorOffline(ctx context.Context, target ProcessorTarget) bool {
	if c == nil || c.store == nil || c.store.Transport() == nil {
		return true
	}
	return checkOffline(ctx, c.store.Transport(), target)
}

func checkOffline(ctx context.Context, tr *processors.Transport, target ProcessorTarget) bool {
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	status, err := tr.Status(probe, target.Endpoint, target.AuthEnv)
	if err != nil {
		// Bad status responses and incompatible contracts cannot establish
		// an outage. Only retry transport failures without charging the item.
		return processors.IsTransportUnavailable(err)
	}
	return status.State != "ready"
}
