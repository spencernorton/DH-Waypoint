package processors

import (
	"github.com/prometheus/client_golang/prometheus"
	"sync"
)

type Metrics struct {
	attempts           *prometheus.CounterVec
	outcomes           *prometheus.CounterVec
	wait               *prometheus.HistogramVec
	duration           *prometheus.HistogramVec
	admission          *prometheus.CounterVec
	jobs               *prometheus.GaugeVec
	registry           *prometheus.GaugeVec
	publicationPending prometheus.Gauge
	publicationOldest  prometheus.Gauge
	strictFallback     *prometheus.CounterVec
	policyExhausted    *prometheus.CounterVec
	typeDisagreement   *prometheus.CounterVec
	finishes           *prometheus.CounterVec
	mu                 sync.Mutex
	seen               map[string][]string
}

func NewMetrics() *Metrics {
	return &Metrics{
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dh_waypoint_processors_attempts_total", Help: "Process-lifetime dispatched optional attempts"}, []string{"processor_id", "generation"}),
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dh_waypoint_processors_outcomes_total", Help: "Process-lifetime optional attempt outcomes"}, []string{"processor_id", "generation", "stage", "outcome"}),
		prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "dh_waypoint_processors_queue_wait_seconds", Help: "Queue waiting before each dispatched attempt", Buckets: prometheus.ExponentialBuckets(0.1, 4, 9)}, []string{"processor_id", "generation", "stage"}),
		prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "dh_waypoint_processors_request_duration_seconds", Help: "Core-measured service request duration", Buckets: prometheus.DefBuckets}, []string{"processor_id", "generation", "stage"}),
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dh_waypoint_processors_admission_total", Help: "Optional admission decisions"}, []string{"outcome"}),
		prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dh_waypoint_processors_jobs", Help: "Retained durable optional jobs"}, []string{"state"}),
		prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dh_waypoint_processors_registry_info", Help: "Active registry execution versions"}, []string{"processor_id", "generation", "version", "model_version", "policy_version"}),
		prometheus.NewGauge(prometheus.GaugeOpts{Name: "dh_waypoint_publication_pending_admission", Help: "Source changes awaiting bounded processor admission"}),
		prometheus.NewGauge(prometheus.GaugeOpts{Name: "dh_waypoint_publication_oldest_pending_admission_seconds", Help: "Age of oldest source change awaiting processor admission"}),
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dh_waypoint_processors_strict_fallback_total", Help: "Endpoints temporarily downgraded to strict v1 wire compatibility"}, []string{"endpoint"}),
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dh_waypoint_processors_policy_retry_exhausted_total", Help: "Policy-step jobs parked after exhausting the retry window"}, []string{"processor_id"}),
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dh_waypoint_processors_type_disagreement_total", Help: "Completed proposals whose content_type differed from core classification"}, []string{"core_type", "processor_type"}),
		prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dh_waypoint_processors_finish_recovery_total", Help: "Recovery of results that a transient database failure kept from being stored: retried, confirmed, pending, recovered, exhausted or unsaved"}, []string{"event"}),
		sync.Mutex{}, map[string][]string{},
	}
}
func (m *Metrics) Collectors() []prometheus.Collector {
	return []prometheus.Collector{m.attempts, m.outcomes, m.wait, m.duration, m.admission, m.jobs, m.registry, m.publicationPending, m.publicationOldest, m.strictFallback, m.policyExhausted, m.typeDisagreement, m.finishes}
}

func (m *Metrics) note(id, generation string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seen[id+"/"+generation] = []string{id, generation}
}
func (m *Metrics) prune(active map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, labels := range m.seen {
		if !active[key] {
			match := prometheus.Labels{"processor_id": labels[0], "generation": labels[1]}
			m.attempts.DeletePartialMatch(match)
			m.outcomes.DeletePartialMatch(match)
			m.wait.DeletePartialMatch(match)
			m.duration.DeletePartialMatch(match)
			delete(m.seen, key)
		}
	}
}
