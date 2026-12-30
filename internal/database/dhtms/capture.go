package dhtms

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Only the first incremental publication of a new torrent is timed. This
// correlation is process-local, never a source of sync or serving decisions.
const maxCaptureSamples = 1024
const captureWindow = 15 * time.Minute

type captureSample struct {
	start      time.Time
	generation uint64
}

type captureTimes struct {
	mu      sync.Mutex
	pending map[string]captureSample
	latency *prometheus.HistogramVec
	missed  prometheus.Counter
}

func newCaptureTimes() captureTimes {
	return captureTimes{
		latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "dh_waypoint_capture_duration_seconds",
			Help:    "Elapsed time from validated metadata to new commit, update commit or first eligible incremental search lease.",
			Buckets: []float64{.05, .1, .25, .5, 1, 2, 5, 10, 30, 60, 120, 300, 900},
		}, []string{"milestone"}),
		missed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dh_waypoint_capture_unobserved_total",
			Help: "New releases not timed to an eligible search lease due to sample capacity or expiry.",
		}),
	}
}

// RecordCommit runs only after the transaction succeeds and before waking sync.
func (m *Metrics) RecordCommit(hash string, received time.Time, created, trackSearch bool) {
	if m == nil || received.IsZero() {
		return
	}
	kind := "update"
	if created {
		kind = "insert"
	}
	m.capture.latency.WithLabelValues(kind).Observe(time.Since(received).Seconds())
	if !created || !trackSearch {
		return
	}
	c := &m.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = make(map[string]captureSample)
	}
	if len(c.pending) >= maxCaptureSamples {
		c.missed.Inc()
		return
	}
	c.pending[hash] = captureSample{start: received}
}

// A grant can be revoked by a later batch in the same drain. Only count it
// once the daemon accepts a lease for that same generation.
func (m *Metrics) capturePolicy(hash string, gen uint64, eligible bool) {
	if m == nil {
		return
	}
	c := &m.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	if sample, ok := c.pending[hash]; ok {
		sample.generation = 0
		if eligible {
			sample.generation = gen
		}
		c.pending[hash] = sample
	}
}

func (m *Metrics) captureLease(gen uint64, now time.Time) {
	if m == nil {
		return
	}
	c := &m.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	for hash, sample := range c.pending {
		elapsed := now.Sub(sample.start)
		switch {
		case elapsed > captureWindow:
			c.missed.Inc()
		case gen != 0 && sample.generation == gen:
			c.latency.WithLabelValues("search_eligible").Observe(elapsed.Seconds())
		default:
			continue
		}
		delete(c.pending, hash)
	}
}
