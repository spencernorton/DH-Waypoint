package admission

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics exposes ingest funnel counters, stage latencies, and retry backlog.
type Metrics struct {
	stageTotal        *prometheus.CounterVec
	stageLat          *prometheus.HistogramVec
	stage3AudioReject *prometheus.CounterVec
	inputDepth        prometheus.Gauge
	retryDepth        prometheus.Gauge
	tapDropped        prometheus.Counter
	tapWritten        prometheus.Counter
}

func NewMetrics() *Metrics {
	return &Metrics{
		stageTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "dh_waypoint",
			Subsystem: "admission",
			Name:      "stage_total",
			Help:      "Pre-DB admission funnel decisions partitioned by stage, outcome, and reason.",
		}, []string{"stage", "outcome", "reason"}),
		stageLat: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "dh_waypoint",
			Subsystem: "admission",
			Name:      "stage_duration_seconds",
			Help:      "Latency of pre-DB admission pipeline stages.",
			Buckets:   []float64{0.001, 0.005, 0.015, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0},
		}, []string{"stage"}),
		stage3AudioReject: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "dh_waypoint",
			Subsystem: "admission",
			Name:      "stage3_audio_reject_total",
			Help:      "Stage 3 release_audio_v1 rollbacks partitioned by verdict.",
		}, []string{"verdict"}),
		inputDepth: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "dh_waypoint",
			Subsystem: "admission",
			Name:      "input_queue_depth",
			Help:      "Items ready for an admission worker, including dispatched retries.",
		}),
		retryDepth: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "dh_waypoint",
			Subsystem: "admission",
			Name:      "retry_queue_depth",
			Help:      "Current number of items waiting in the bounded transient-error retry buffer.",
		}),
		tapDropped: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "dh_waypoint",
			Subsystem: "admission",
			Name:      "telemetry_tap_dropped_total",
			Help:      "Telemetry tap records dropped due to backpressure or disk cap.",
		}),
		tapWritten: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "dh_waypoint",
			Subsystem: "admission",
			Name:      "telemetry_tap_written_total",
			Help:      "Telemetry tap records written to sink.",
		}),
	}
}

func (m *Metrics) Collectors() []prometheus.Collector {
	return []prometheus.Collector{m.stageTotal, m.stageLat, m.stage3AudioReject, m.inputDepth, m.retryDepth, m.tapDropped, m.tapWritten}
}

func (m *Metrics) ObserveStage3AudioReject(verdict string) {
	if m == nil {
		return
	}
	if verdict == "" {
		verdict = "unknown"
	}
	m.stage3AudioReject.WithLabelValues(verdict).Inc()
}

func (m *Metrics) ObserveStage(stage, outcome, reason string) {
	if m == nil {
		return
	}
	m.stageTotal.WithLabelValues(stage, outcome, reason).Inc()
}

func (m *Metrics) ObserveLatency(stage string, d time.Duration) {
	if m == nil {
		return
	}
	m.stageLat.WithLabelValues(stage).Observe(d.Seconds())
}

func (m *Metrics) SetRetryDepth(n int) {
	if m == nil {
		return
	}
	m.retryDepth.Set(float64(n))
}

func (m *Metrics) ObserveTapWritten() {
	if m == nil {
		return
	}
	m.tapWritten.Inc()
}

func (m *Metrics) ObserveTapDropped() {
	if m == nil {
		return
	}
	m.tapDropped.Inc()
}
