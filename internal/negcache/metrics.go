package negcache

import "github.com/prometheus/client_golang/prometheus"

// Metrics exposes operational telemetry for the negative hash cache.
type Metrics struct {
	lookups *prometheus.CounterVec
	writes  *prometheus.CounterVec
	evicts  prometheus.Counter
	slots   prometheus.Gauge
}

func NewMetrics() *Metrics {
	return &Metrics{
		lookups: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "dh_waypoint",
			Subsystem: "negcache",
			Name:      "lookups_total",
			Help:      "Negative hash cache lookups partitioned by outcome (hit, miss, expired).",
		}, []string{"result"}),
		writes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "dh_waypoint",
			Subsystem: "negcache",
			Name:      "writes_total",
			Help:      "Negative hash cache writes partitioned by rejection reason.",
		}, []string{"reason"}),
		evicts: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "dh_waypoint",
			Subsystem: "negcache",
			Name:      "evictions_total",
			Help:      "Negative hash cache oldest-expiry bucket evictions.",
		}),
		slots: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "dh_waypoint",
			Subsystem: "negcache",
			Name:      "capacity_slots",
			Help:      "Total fixed slot capacity of the negative hash cache.",
		}),
	}
}

func (m *Metrics) Collectors() []prometheus.Collector {
	return []prometheus.Collector{m.lookups, m.writes, m.evicts, m.slots}
}

func (m *Metrics) ObserveLookup(result string, n int) {
	if m == nil || n <= 0 {
		return
	}
	m.lookups.WithLabelValues(result).Add(float64(n))
}

func (m *Metrics) ObserveWrite(reason Reason, n int) {
	if m == nil || n <= 0 {
		return
	}
	m.writes.WithLabelValues(reason.String()).Add(float64(n))
}

func (m *Metrics) ObserveEviction(n int) {
	if m == nil || n <= 0 {
		return
	}
	m.evicts.Add(float64(n))
}

func (m *Metrics) SetCapacity(slots uint64) {
	if m == nil {
		return
	}
	m.slots.Set(float64(slots))
}
