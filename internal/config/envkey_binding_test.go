package config

import (
	"github.com/go-playground/validator/v10"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/contentfilter"
	"github.com/spencernorton/DH-Waypoint/internal/config/configresolver"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/eventprune"
	"github.com/spencernorton/DH-Waypoint/internal/evidence"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/metainforequester"
	"github.com/spencernorton/DH-Waypoint/internal/seeds"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"testing"
	"time"
)

func TestEnvBinding_CsamBlocklistFeedUrls(t *testing.T) {
	const wantURL = "https://feed.example.invalid/list.txt"
	env := map[string]string{
		"CSAM_BLOCKLIST_FEED_URLS": wantURL,
	}
	resolved := resolveSectionFromEnv(t, "csam_blocklist", csamblocklist.NewDefaultConfig(), env)
	cfg, ok := resolved.(csamblocklist.Config)
	if !ok {
		t.Fatalf("resolved value is %T, want csamblocklist.Config", resolved)
	}
	if len(cfg.FeedUrls) != 1 || cfg.FeedUrls[0] != wantURL {
		t.Fatalf("CSAM_BLOCKLIST_FEED_URLS did not bind: FeedUrls=%v, want [%q]",
			cfg.FeedUrls, wantURL)
	}
}

// CSAM_SWEEP_MODE is the documented name of the one sweep setting. A value
// that is not a mode fails the start: it must not fall back to deleting.
func TestEnvBinding_CsamSweepMode(t *testing.T) {
	resolved := resolveSectionFromEnv(t, "csam_sweep", csamblocklist.NewDefaultSweepConfig(), map[string]string{"CSAM_SWEEP_MODE": "dry_run"})
	if cfg, ok := resolved.(csamblocklist.SweepConfig); !ok || cfg.Mode != csamblocklist.SweepDryRun {
		t.Fatalf("CSAM_SWEEP_MODE=dry_run did not bind: %#v", resolved)
	}
	resolved = resolveSectionFromEnv(t, "csam_sweep", csamblocklist.NewDefaultSweepConfig(), nil)
	if cfg, ok := resolved.(csamblocklist.SweepConfig); !ok || cfg.Mode != csamblocklist.SweepApply {
		t.Fatalf("the default is not apply: %#v", resolved)
	}
	_, err := resolveRootNode(
		[]configresolver.Resolver{configresolver.NewEnv(map[string]string{"CSAM_SWEEP_MODE": "dryrun"})},
		validator.New(), Spec{Key: "csam_sweep", DefaultValue: csamblocklist.NewDefaultSweepConfig()})
	if err == nil {
		t.Fatal("an unknown CSAM_SWEEP_MODE was accepted")
	}
}

// TestEnvBinding_ContentFilterDropLossyAudioOnly proves the documented env var
// CONTENT_FILTER_DROP_LOSSY_AUDIO_ONLY binds the renamed DropLossyAudioOnly
// field (the rename that dodged the DropMP3Only digit-split footgun). It also
// pins that the legacy CONTENT_FILTER_DROP_MP_3_ONLY no longer binds the field
// through the resolver — its honoring now lives in the provideFilter back-compat
// shim, asserted by TestApplyDropLossyAudioOnlyBackCompat in contentfilterfx.

func TestEnvBinding_ContentFilterDropLossyAudioOnly(t *testing.T) {
	// Default is true; assert the working env var can flip it to false.
	env := map[string]string{
		"CONTENT_FILTER_DROP_LOSSY_AUDIO_ONLY": "false",
	}
	resolved := resolveSectionFromEnv(t, "content_filter", contentfilter.NewDefaultConfig(), env)
	cfg, ok := resolved.(contentfilter.Config)
	if !ok {
		t.Fatalf("resolved value is %T, want contentfilter.Config", resolved)
	}
	if cfg.DropLossyAudioOnly {
		t.Fatalf("CONTENT_FILTER_DROP_LOSSY_AUDIO_ONLY=false did not bind: DropLossyAudioOnly=true")
	}

	// The legacy env var must NOT bind the renamed field through the resolver
	// (the default true survives) — back-compat is handled in provideFilter, not here.
	envLegacy := map[string]string{
		"CONTENT_FILTER_DROP_MP_3_ONLY": "false",
	}
	resolvedLegacy := resolveSectionFromEnv(t, "content_filter", contentfilter.NewDefaultConfig(), envLegacy)
	cfgLegacy, ok := resolvedLegacy.(contentfilter.Config)
	if !ok {
		t.Fatalf("resolved value is %T, want contentfilter.Config", resolvedLegacy)
	}
	if !cfgLegacy.DropLossyAudioOnly {
		t.Fatalf("legacy CONTENT_FILTER_DROP_MP_3_ONLY unexpectedly bound the renamed " +
			"DropLossyAudioOnly field through the resolver; back-compat must be shim-only")
	}
}

// TestEnvBinding_ContentFilterLLMApiStyle asserts the documented env var
// CONTENT_FILTER_LLM_API_STYLE binds to LLMApiStyle (the rename that dodged the
// stacked-acronym footgun; the old LLMAPIStyle would have bound LLMAPI_STYLE).

func TestEnvBinding_SeedsTrackerUrls(t *testing.T) {
	env := map[string]string{
		"SEEDS_ENABLED":          "true",
		"SEEDS_ENABLE_WRITE":     "true",
		"SEEDS_TRACKER_URLS":     "udp://a.example:1337/announce,udp://b.example:6969/announce",
		"SEEDS_BATCH_SIZE":       "123",
		"SEEDS_MIN_RESCRAPE_AGE": "6h",
	}
	resolved := resolveSectionFromEnv(t, "seeds", seeds.NewDefaultConfig(), env)
	cfg, ok := resolved.(seeds.Config)
	if !ok {
		t.Fatalf("resolved value is %T, want seeds.Config", resolved)
	}
	if !cfg.Enabled || !cfg.EnableWrite {
		t.Fatalf("SEEDS_ENABLED/SEEDS_ENABLE_WRITE did not bind: %+v", cfg)
	}
	if len(cfg.TrackerUrls) != 2 ||
		cfg.TrackerUrls[0] != "udp://a.example:1337/announce" ||
		cfg.TrackerUrls[1] != "udp://b.example:6969/announce" {
		t.Fatalf("SEEDS_TRACKER_URLS did not bind: TrackerUrls=%v", cfg.TrackerUrls)
	}
	if cfg.BatchSize != 123 {
		t.Fatalf("SEEDS_BATCH_SIZE did not bind: BatchSize=%d, want 123", cfg.BatchSize)
	}
	if cfg.MinRescrapeAge.Hours() != 6 {
		t.Fatalf("SEEDS_MIN_RESCRAPE_AGE did not bind: MinRescrapeAge=%s, want 6h", cfg.MinRescrapeAge)
	}
}

// TestEnvBinding_ComposeKeys pins the documented backend Compose keys and
// optional processing integrations against the section each configures.
//
// Both files shipped keys carrying a `BITMAGNET_` prefix that binds to
// nothing: the resolver joins the section key with the ToSnake'd Go field
// names and uppercases (see resolveStructNode and
// configresolver.envResolver.Resolve) — there is no prefix in the scheme at
// all. An unmatched key is not an error, so anyone deploying from those files
// got the default value silently. Production (Galactic-Torrent, 105 env vars)
// has always used the unprefixed spelling; the compose files were the
// outliers.
//
// Each case is asserted in both directions: the documented key must bind
// every field it names, and the legacy `BITMAGNET_`-prefixed spelling must
// bind nothing, so a well-meaning "restore the prefix" cannot pass.
//
// The `evidence` section carried the same defect in a shape of its own (an
// indexed INSTANCES_0 list against named struct slots); its keys are pinned by
// TestEnvBinding_EvidenceSources rather than duplicated here.

func TestEnvBinding_EvidenceSources(t *testing.T) {
	env := map[string]string{
		"EVIDENCE_QB_POLL_INTERVAL":  "7m",
		"EVIDENCE_QB_ALPHA_BASE_URL": "http://qb:8080",
		"EVIDENCE_QB_ALPHA_USERNAME": "user",
		"EVIDENCE_QB_ALPHA_PASSWORD": "pass",
		"EVIDENCE_SONARR_BASE_URL":   "http://sonarr:8989",
		"EVIDENCE_SONARR_API_KEY":    "key",
		"EVIDENCE_LIVENESS_ENABLED":  "true",
	}
	resolved := resolveSectionFromEnv(t, "evidence", evidence.NewDefaultConfig(), env)
	cfg, ok := resolved.(evidence.Config)
	if !ok {
		t.Fatalf("resolved value is %T, want evidence.Config", resolved)
	}
	if cfg.QBPollInterval != 7*time.Minute {
		t.Errorf("QBPollInterval = %v, want 7m", cfg.QBPollInterval)
	}
	qb := cfg.QBSlots()
	if len(qb) != 1 || qb[0].Name != "qb-alpha" || qb[0].BaseURL != "http://qb:8080" || qb[0].Username != "user" || qb[0].Password != "pass" {
		t.Fatalf("qb slots did not bind: %+v", qb)
	}
	arr := cfg.ArrSlots()
	if len(arr) != 1 || arr[0].Name != "sonarr" || arr[0].BaseURL != "http://sonarr:8989" || arr[0].APIKey != "key" {
		t.Fatalf("arr slots did not bind: %+v", arr)
	}
	if !cfg.Liveness.Enabled {
		t.Error("EVIDENCE_LIVENESS_ENABLED did not bind")
	}
}

// TestEnvBinding_EventPruneRetentions pins the documented EVENTPRUNE_* names,
// including the QB acronym that a snake-case split could have broken.
func TestEnvBinding_EventPruneRetentions(t *testing.T) {
	resolved := resolveSectionFromEnv(t, "eventprune", eventprune.NewDefaultConfig(), map[string]string{
		"EVENTPRUNE_FEEDBACK_RETENTION":            "48h",
		"EVENTPRUNE_QB_STATE_RETENTION":            "0",
		"EVENTPRUNE_VERDICT_EVENT_RETENTION":       "720h",
		"EVENTPRUNE_APPLICATION_RESULTS_RETENTION": "1440h",
		"EVENTPRUNE_BATCH_SIZE":                    "100",
		"EVENTPRUNE_INTERVAL":                      "6h",
		"EVENTPRUNE_DHTMS_OUTBOX_RETENTION":        "12h",
	})
	cfg, ok := resolved.(eventprune.Config)
	if !ok {
		t.Fatalf("resolved value is %T, want eventprune.Config", resolved)
	}
	want := eventprune.Config{Interval: 6 * time.Hour, BatchSize: 100, FeedbackRetention: 48 * time.Hour, VerdictEventRetention: 720 * time.Hour, ApplicationResultsRetention: 1440 * time.Hour, DHTMSOutboxRetention: 12 * time.Hour}
	if cfg != want {
		t.Fatalf("EVENTPRUNE_* did not bind: got %+v, want %+v", cfg, want)
	}
}

func resolveSectionFromEnv(t *testing.T, sectionKey string, defaultValue interface{}, env map[string]string) interface{} {
	t.Helper()
	val := validator.New()
	resolvers := []configresolver.Resolver{configresolver.NewEnv(env)}
	node, err := resolveRootNode(resolvers, val, Spec{Key: sectionKey, DefaultValue: defaultValue})
	if err != nil {
		t.Fatalf("resolveRootNode(%q): %v", sectionKey, err)
	}
	return node.Value
}

func TestEnvBinding_TorznabMagnetTrackers(t *testing.T) {
	env := map[string]string{
		"TORZNAB_MAGNET_TRACKERS":  "udp://a.example:1337/announce,udp://b.example:6969/announce",
		"TORZNAB_RSS_SETTLE_DELAY": "30s",
	}
	resolved := resolveSectionFromEnv(t, "torznab", torznab.NewDefaultConfig(), env)
	cfg, ok := resolved.(torznab.Config)
	if !ok {
		t.Fatalf("resolved value is %T, want torznab.Config", resolved)
	}
	if len(cfg.MagnetTrackers) != 2 ||
		cfg.MagnetTrackers[0] != "udp://a.example:1337/announce" ||
		cfg.MagnetTrackers[1] != "udp://b.example:6969/announce" {
		t.Fatalf("TORZNAB_MAGNET_TRACKERS did not bind: MagnetTrackers=%v", cfg.MagnetTrackers)
	}
	if cfg.RssSettleDelay != 30*time.Second {
		t.Fatalf("TORZNAB_RSS_SETTLE_DELAY did not bind: got %v, want 30s", cfg.RssSettleDelay)
	}
}

func TestEnvBinding_MetainfoRequesterDisableUtpMse(t *testing.T) {
	resolved := resolveSectionFromEnv(t, "metainfo_requester", metainforequester.NewDefaultConfig(), map[string]string{
		"METAINFO_REQUESTER_DISABLE_UTP_MSE": "true",
	})
	cfg, ok := resolved.(metainforequester.Config)
	if !ok {
		t.Fatalf("resolved value is %T, want metainforequester.Config", resolved)
	}
	if !cfg.DisableUtpMse {
		t.Fatalf("METAINFO_REQUESTER_DISABLE_UTP_MSE=true did not bind: DisableUtpMse=false")
	}
}
