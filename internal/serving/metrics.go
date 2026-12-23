package serving

import "github.com/prometheus/client_golang/prometheus"

// Metrics exposes resolved visibility settings without row identity or content.
type Metrics struct{ config *prometheus.GaugeVec }

func NewMetrics(cfg Config) *Metrics {
	m := &Metrics{config: prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "dh_waypoint_serving_config", Help: "Resolved consumer visibility policy; not proof of classification accuracy.",
	}, []string{"setting"})}
	m.config.WithLabelValues("quarantine_exclusion").Set(1)
	m.config.WithLabelValues("quarantine_snapshot_binding_required").Set(1)
	var adult float64
	if cfg.ExcludeAdult {
		adult = 1
	}
	m.config.WithLabelValues("exclude_adult").Set(adult)
	var review float64
	if cfg.RequiredProcessor != "" {
		review = 1
	}
	m.config.WithLabelValues("required_publication_review").Set(review)
	var englishAudio float64
	if cfg.RequireEnglishMainAudio {
		englishAudio = 1
	}
	m.config.WithLabelValues("require_english_main_audio").Set(englishAudio)
	var trackLikelyServe, trackLikelyAdmit float64
	if cfg.ServeEnglishTrackLikely {
		trackLikelyServe = 1
	}
	if cfg.AdmitEnglishTrackLikely {
		trackLikelyAdmit = 1
	}
	m.config.WithLabelValues("serve_english_track_likely").Set(trackLikelyServe)
	m.config.WithLabelValues("admit_english_track_likely").Set(trackLikelyAdmit)
	var continuity float64
	if cfg.AllowCapabilityContinuity {
		continuity = 1
	}
	m.config.WithLabelValues("allow_capability_continuity").Set(continuity)
	var payload float64
	if cfg.RequiredPayloadVerifierArtifactDigest != "" {
		payload = 1
	}
	m.config.WithLabelValues("required_payload_evidence").Set(payload)
	return m
}

func (m *Metrics) Collectors() []prometheus.Collector { return []prometheus.Collector{m.config} }
