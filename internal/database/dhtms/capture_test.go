package dhtms

import (
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func captured(t *testing.T, m *Metrics) map[string]uint64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(m.Collectors()...)
	all, err := reg.Gather()
	require.NoError(t, err)
	out := make(map[string]uint64)
	for _, f := range all {
		if f.GetName() != "dh_waypoint_capture_duration_seconds" {
			continue
		}
		for _, metric := range f.Metric {
			out[metric.Label[0].GetValue()] = metric.Histogram.GetSampleCount()
		}
	}
	return out
}

func TestCaptureTimesOnlyObserveEligibleLeasedGeneration(t *testing.T) {
	m := NewMetrics()
	start := time.Now()
	m.RecordCommit("update", start, false, true)
	m.RecordCommit("new", start, true, true)
	m.RecordCommit("private", start, true, false)
	m.capturePolicy("private", 17, true)
	m.capturePolicy("new", 17, true)
	m.captureLease(18, start.Add(time.Second))
	m.capturePolicy("new", 18, true)
	m.capturePolicy("new", 18, false)
	m.captureLease(18, start.Add(time.Second))
	require.Equal(t, map[string]uint64{"insert": 2, "update": 1}, captured(t, m))
	m.capturePolicy("new", 18, true)
	m.captureLease(18, start.Add(2*time.Second))
	m.captureLease(18, start.Add(3*time.Second))
	require.Equal(t, uint64(1), captured(t, m)["search_eligible"])
	require.Empty(t, m.capture.pending)
	for i := 0; i <= maxCaptureSamples; i++ {
		m.RecordCommit(fmt.Sprint(i), start, true, true)
	}
	require.Len(t, m.capture.pending, maxCaptureSamples)
	require.Equal(t, 1.0, testutil.ToFloat64(m.capture.missed))
	m.captureLease(18, start.Add(captureWindow+time.Second))
	require.Empty(t, m.capture.pending)
	require.Equal(t, float64(maxCaptureSamples+1), testutil.ToFloat64(m.capture.missed))
}

func TestCaptureTimingFollowsRealSyncPath(t *testing.T) {
	db := newFileTreeDB()
	_, s := newCappedDaemon(t, db)
	key := db.add(1, "Synthetic.Orbit.mkv", syntheticPaths(2, 60))
	db.queue("upsert", 1)
	s.metrics.RecordCommit(key, time.Now(), true, true)
	require.NoError(t, s.SyncOnce(t.Context()))
	require.Equal(t, uint64(1), captured(t, s.metrics)["search_eligible"])
}
