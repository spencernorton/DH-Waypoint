package handler

import (
	"context"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/model"
)

func TestNewDefaultCheckInterval(t *testing.T) {
	t.Parallel()

	h := New("test_queue", func(context.Context, model.QueueJob) error { return nil })
	if h.CheckInterval != 2*time.Second {
		t.Fatalf("CheckInterval = %v, want 2s", h.CheckInterval)
	}
}
