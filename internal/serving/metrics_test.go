package serving

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestServingMetricsExposeResolvedPolicySettings(t *testing.T) {
	mOff := NewMetrics(Config{})
	require.Equal(t, 1.0, testutil.ToFloat64(mOff.config.WithLabelValues("quarantine_exclusion")))
	require.Equal(t, 1.0, testutil.ToFloat64(mOff.config.WithLabelValues("quarantine_snapshot_binding_required")))
	require.Equal(t, 0.0, testutil.ToFloat64(mOff.config.WithLabelValues("exclude_adult")))
	require.Equal(t, 0.0, testutil.ToFloat64(mOff.config.WithLabelValues("required_publication_review")))
	require.Equal(t, 0.0, testutil.ToFloat64(mOff.config.WithLabelValues("require_english_main_audio")))
	require.Equal(t, 0.0, testutil.ToFloat64(mOff.config.WithLabelValues("serve_english_track_likely")))
	require.Equal(t, 0.0, testutil.ToFloat64(mOff.config.WithLabelValues("admit_english_track_likely")))
	require.Equal(t, 0.0, testutil.ToFloat64(mOff.config.WithLabelValues("allow_capability_continuity")))
	require.Equal(t, 0.0, testutil.ToFloat64(mOff.config.WithLabelValues("required_payload_evidence")))

	digest := strings.Repeat("a", 64)
	mOn := NewMetrics(Config{
		ExcludeAdult:                          true,
		RequiredProcessor:                     "synthetic-proc",
		RequiredProcessorArtifactDigest:       digest,
		RequireEnglishMainAudio:               true,
		ServeEnglishTrackLikely:               true,
		AdmitEnglishTrackLikely:               true,
		AllowCapabilityContinuity:             true,
		RequiredPayloadVerifierArtifactDigest: digest,
	})
	require.Equal(t, 1.0, testutil.ToFloat64(mOn.config.WithLabelValues("quarantine_exclusion")))
	require.Equal(t, 1.0, testutil.ToFloat64(mOn.config.WithLabelValues("quarantine_snapshot_binding_required")))
	require.Equal(t, 1.0, testutil.ToFloat64(mOn.config.WithLabelValues("exclude_adult")))
	require.Equal(t, 1.0, testutil.ToFloat64(mOn.config.WithLabelValues("required_publication_review")))
	require.Equal(t, 1.0, testutil.ToFloat64(mOn.config.WithLabelValues("require_english_main_audio")))
	require.Equal(t, 1.0, testutil.ToFloat64(mOn.config.WithLabelValues("serve_english_track_likely")))
	require.Equal(t, 1.0, testutil.ToFloat64(mOn.config.WithLabelValues("admit_english_track_likely")))
	require.Equal(t, 1.0, testutil.ToFloat64(mOn.config.WithLabelValues("allow_capability_continuity")))
	require.Equal(t, 1.0, testutil.ToFloat64(mOn.config.WithLabelValues("required_payload_evidence")))
}
