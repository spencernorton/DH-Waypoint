package serving_test

import (
	"strings"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/stretchr/testify/require"
)

func trackLikelyConfig() serving.Config {
	return serving.Config{ExcludeAdult: true, RequireEnglishMainAudio: true, RequiredProcessor: "synthetic-reviewer",
		RequiredProcessorArtifactDigest: strings.Repeat("a", 64), AllowCapabilityContinuity: true}
}

func TestEnglishTrackLikelySettingsDefaultOffAndNeedReview(t *testing.T) {
	for _, broken := range []serving.Config{
		{ServeEnglishTrackLikely: true},
		{AdmitEnglishTrackLikely: true},
		{ServeEnglishTrackLikely: true, AdmitEnglishTrackLikely: true, RequiredProcessor: "synthetic-reviewer", RequiredProcessorArtifactDigest: strings.Repeat("a", 64)},
	} {
		_, err := serving.NewPolicy(broken, []string{"syntheticadult"}, []string{"mkv"})
		require.Error(t, err)
	}
	cfg := trackLikelyConfig()
	cfg.ServeEnglishTrackLikely, cfg.AdmitEnglishTrackLikely = true, true
	_, err := serving.NewPolicy(cfg, []string{"syntheticadult"}, []string{"mkv"})
	require.NoError(t, err)
}

func TestEnglishTrackLikelyFilterAndFingerprint(t *testing.T) {
	newPolicy := func(cfg serving.Config) *serving.Policy {
		p, err := serving.NewPolicy(cfg, []string{"syntheticadult"}, []string{"mkv"})
		require.NoError(t, err)
		return p
	}
	gateSQL := func(p *serving.Policy) string {
		gate, ok := p.PublicationGateCondition("torrents")
		require.True(t, ok)
		return gate.SQL
	}
	off := newPolicy(trackLikelyConfig())
	require.Contains(t, gateSQL(off), "IN ('english_main','english_dub')")
	require.NotContains(t, gateSQL(off), "english_track_likely")
	require.False(t, off.ServesEnglishTrackLikely())

	cfg := trackLikelyConfig()
	cfg.ServeEnglishTrackLikely = true
	on := newPolicy(cfg)
	require.Contains(t, gateSQL(on), "IN ('english_main','english_dub','english_track_likely')")
	require.True(t, on.ServesEnglishTrackLikely())

	// Admission alone changes nothing a reader can see, so it must not change the fingerprint
	// (which would force a search index rebuild).
	cfg = trackLikelyConfig()
	cfg.AdmitEnglishTrackLikely = true
	require.Equal(t, off.Fingerprint(), newPolicy(cfg).Fingerprint())
	require.NotEqual(t, off.Fingerprint(), on.Fingerprint())

	// With both settings off this change leaves the fingerprint exactly as it is without it, so
	// deploying it alone does not rebuild the search index. Values taken from a build of main
	// without this change.
	require.Equal(t, "186729c6a986f27ba58b2b3ad498d92ca562f3c8f81cfbe1f2113ef15748677a", off.Fingerprint())
	empty, err := serving.NewPolicy(serving.Config{}, []string{"syntheticadult"}, []string{"mkv"})
	require.NoError(t, err)
	require.Equal(t, "ca8921ac2014d3bd876927ea1885ec75d624e5e56b7fc3b45f0e9e7aaed9ce8b", empty.Fingerprint())
	// A nil policy serves nothing extra.
	require.False(t, (*serving.Policy)(nil).ServesEnglishTrackLikely())
}

func TestPublicationAudioHeaderSaysWhenTracksAreInferred(t *testing.T) {
	require.Equal(t, "", serving.Config{}.AudioContract())
	require.Equal(t, serving.PublicationAudioContract, trackLikelyConfig().AudioContract())
	cfg := trackLikelyConfig()
	cfg.AdmitEnglishTrackLikely = true
	require.Equal(t, serving.PublicationAudioContract, cfg.AudioContract(), "admission alone changes no listing")
	cfg.ServeEnglishTrackLikely = true
	require.Equal(t, serving.PublicationAudioContractTrackLikely, cfg.AudioContract())
}
