package config

import (
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
	"time"
)

func TestServingAdultExclusionIsExplicitAndDefaultsOff(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		env := map[string]string{}
		if enabled {
			env["SERVING_EXCLUDE_ADULT"] = "true"
		}
		cfg := resolveSectionFromEnv(t, "serving", serving.Config{}, env).(serving.Config)
		require.Equal(t, enabled, cfg.ExcludeAdult)
	}
}

func TestEnglishTrackLikelySettingsAreExplicitAndDefaultOff(t *testing.T) {
	off := resolveSectionFromEnv(t, "serving", serving.Config{}, map[string]string{}).(serving.Config)
	require.False(t, off.ServeEnglishTrackLikely)
	require.False(t, off.AdmitEnglishTrackLikely)
	on := resolveSectionFromEnv(t, "serving", serving.Config{}, map[string]string{
		"SERVING_SERVE_ENGLISH_TRACK_LIKELY": "true",
		"SERVING_ADMIT_ENGLISH_TRACK_LIKELY": "true",
	}).(serving.Config)
	require.True(t, on.ServeEnglishTrackLikely)
	require.True(t, on.AdmitEnglishTrackLikely)
}

func TestRequiredPublicationReviewEnvironmentIsPinned(t *testing.T) {
	cfg := resolveSectionFromEnv(t, "serving", serving.Config{}, map[string]string{
		"SERVING_REQUIRE_ENGLISH_MAIN_AUDIO":                "true",
		"SERVING_REQUIRE_BOOK_ENGLISH_TEXT":                 "true",
		"SERVING_GAME_PC_MIN_PIN_AGE_HOURS":                 "48",
		"SERVING_MEMBER_AUTH_TOKEN":                         strings.Repeat("m", 32),
		"SERVING_REQUIRED_PROCESSOR":                        "synthetic-reviewer",
		"SERVING_REQUIRED_PROCESSOR_ARTIFACT_DIGEST":        strings.Repeat("a", 64),
		"SERVING_PREVIOUS_PROCESSOR_ARTIFACT_DIGEST":        strings.Repeat("d", 64),
		"SERVING_ALLOW_CAPABILITY_CONTINUITY":               "true",
		"SERVING_REQUIRED_PAYLOAD_VERIFIER_ARTIFACT_DIGEST": strings.Repeat("b", 64),
		"SERVING_PREVIOUS_PAYLOAD_VERIFIER_ARTIFACT_DIGEST": strings.Repeat("c", 64),
	}).(serving.Config)
	require.True(t, cfg.RequireEnglishMainAudio)
	require.True(t, cfg.RequireBookEnglishText)
	require.Equal(t, 48, cfg.GamePCMinPinAgeHours)
	require.Equal(t, strings.Repeat("m", 32), cfg.MemberAuthToken)
	require.Equal(t, "synthetic-reviewer", cfg.RequiredProcessor)
	require.Equal(t, strings.Repeat("a", 64), cfg.RequiredProcessorArtifactDigest)
	require.Equal(t, strings.Repeat("d", 64), cfg.PreviousProcessorArtifactDigest)
	require.True(t, cfg.AllowCapabilityContinuity)
	require.Equal(t, strings.Repeat("b", 64), cfg.RequiredPayloadVerifierArtifactDigest)
	require.Equal(t, strings.Repeat("c", 64), cfg.PreviousPayloadVerifierArtifactDigest)
	processorCfg := resolveSectionFromEnv(t, "processors", processors.NewDefaultConfig(), map[string]string{
		"PROCESSORS_PAYLOAD_VERIFIER_TOKEN":  strings.Repeat("s", 48),
		"PROCESSORS_POLICY_MAX_RETRY_WINDOW": "45m",
	}).(processors.Config)
	require.Equal(t, strings.Repeat("s", 48), string(processorCfg.PayloadVerifierToken))
	require.Equal(t, 45*time.Minute, processorCfg.PolicyMaxRetryWindow)
	_, err := serving.NewPolicy(cfg, []string{"syntheticadult"}, []string{"mkv"})
	require.NoError(t, err)
	for _, broken := range []serving.Config{
		{RequireEnglishMainAudio: true},
		{RequiredProcessor: "synthetic-reviewer"},
		{RequiredProcessorArtifactDigest: strings.Repeat("a", 64)},
		{RequiredProcessor: "synthetic-reviewer", RequiredProcessorArtifactDigest: "latest"},
		{RequiredProcessor: "synthetic-reviewer", RequiredProcessorArtifactDigest: strings.Repeat("a", 64), PreviousPayloadVerifierArtifactDigest: strings.Repeat("c", 64)},
		{RequiredProcessor: "synthetic-reviewer", RequiredProcessorArtifactDigest: strings.Repeat("a", 64), RequiredPayloadVerifierArtifactDigest: strings.Repeat("b", 64), PreviousPayloadVerifierArtifactDigest: "invalid"},
	} {
		_, err = serving.NewPolicy(broken, []string{"syntheticadult"}, []string{"mkv"})
		require.Error(t, err)
	}
}
