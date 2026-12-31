// Package admission implements an opt-in, pre-database, mapped-only realtime
// torrent admission pipeline.
//
// When Mode is "legacy" (default), DHT crawls follow the historical path
// (persist raw torrent -> async classifier -> async processor).
//
// When Mode is "mapped_only", every fetched torrent must pass four sequential
// gates IN MEMORY before touching PostgreSQL:
//   - Stage 0: Deterministic safety, privacy, name-policy, and media-family gate.
//   - Stage 1: Batched in-flight external processor review (processorapi/v1).
//   - Stage 2: Dual-extraction canonical catalog mapping (content_id required).
//   - Stage 3: Single-transaction PostgreSQL commit + immediate DH-TMS wake.
//
// Rejected and unmapped hashes are stored only in the compact negative hash
// cache (negcache), keeping the relational index strictly mapped and compact.
package admission

import (
	"strings"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/originpins"
)

const (
	ModeLegacy     = "legacy"
	ModeMappedOnly = "mapped_only"
)

// Config controls the pre-database admission pipeline.
// Registered as "admission" on configfx; env prefix ADMISSION_*.
type Config struct {
	// Mode selects "legacy" (default) or "mapped_only".
	Mode string `yaml:"mode"`

	// AllowedMediaFamilies restricts Stage 0 to torrents carrying allowed
	// media extensions (v1 default: ["video"]).
	AllowedMediaFamilies []string `yaml:"allowed_media_families"`

	// AllowedContentTypes restricts Stage 1 admission to the configured
	// content types (default: ["movie", "tv_show"]). Predicted types must also
	// intersect Stage 0's independently matched media families.
	AllowedContentTypes []string `yaml:"allowed_content_types"`

	// GameSaveFilesThreshold caps stored file-list entries for admitted game
	// releases (game_rom / game_pc) so multi-thousand-file game trees persist
	// their complete compressed file bundle instead of truncating at 256 files.
	GameSaveFilesThreshold uint `yaml:"game_save_files_threshold"`

	// BatchSize bounds micro-batches sent to /v1/process_batch (1..32).
	BatchSize int `yaml:"batch_size"`

	// BatchLinger bounds how long a partial micro-batch waits before flushing.
	BatchLinger time.Duration `yaml:"batch_linger"`

	// Workers sets concurrent Stage 1->2->3 pipeline workers.
	Workers int `yaml:"workers"`

	// QueueCapacity bounds the in-flight channel between crawler and admission.
	QueueCapacity int `yaml:"queue_capacity"`

	// RetryQueueCapacity bounds the in-memory retry buffer for transient
	// processor unavailability (never negatively cached).
	RetryQueueCapacity int `yaml:"retry_queue_capacity"`

	// MaxRetries caps transient processor retries per item before dropping
	// without negative caching.
	MaxRetries int `yaml:"max_retries"`

	// TelemetrySinkDir enables an optional non-blocking JSONL telemetry tap for
	// external training/analytics pipelines. Empty disables the tap.
	TelemetrySinkDir string `yaml:"telemetry_sink_dir"`

	// TelemetryMaxBytes hard-caps total bytes written under TelemetrySinkDir.
	TelemetryMaxBytes int64 `yaml:"telemetry_max_bytes"`

	// TelemetrySampleRefusals replaces the tap's stream of all outcomes with a
	// bounded 30-day sample of final refusals that keeps each complete file
	// list. It needs TelemetrySinkDir and is off by default. Accepted, private
	// and blocked torrents are never sampled.
	TelemetrySampleRefusals bool `yaml:"telemetry_sample_refusals"`

	// SkipApplicationJSON omits persisting processor_applications JSON rows on
	// Stage 3 commits, computing release_audio_v1 via transaction-local receipt GUC.
	SkipApplicationJSON bool `yaml:"skip_application_json"`

	// OpenLibraryEnabled opts in to live Open Library HTTP lookups during Stage 2
	// ebook catalog mapping when local PostgreSQL / offline indexes miss.
	OpenLibraryEnabled bool `yaml:"openlibrary_enabled"`

	// OpenLibraryBaseURL overrides the Open Library API base URL (default https://openlibrary.org).
	OpenLibraryBaseURL string `yaml:"openlibrary_base_url"`

	// IGDBEnabled opts in to live IGDB v4 HTTP lookups during Stage 2 game
	// catalog mapping when local PostgreSQL / offline DAT indexes miss.
	IGDBEnabled     bool   `yaml:"igdb_enabled"`
	IGDBBaseURL     string `yaml:"igdb_base_url"`
	IGDBClientID    string `yaml:"igdb_client_id"`
	IGDBAccessToken string `yaml:"igdb_access_token"`

	// SteamEnabled opts in to live Steam Store HTTP lookups for PC game catalog mapping.
	SteamEnabled bool   `yaml:"steam_enabled"`
	SteamBaseURL string `yaml:"steam_base_url"`

	// OriginPinningEnabled opts in to cryptographic origin-pinning verification
	// for game_pc admission (OFF by default; game_pc fails closed when false).
	OriginPinningEnabled  bool                      `yaml:"origin_pinning_enabled"`
	OriginPinPublicKeyHex string                    `yaml:"origin_pin_public_key_hex"`
	OriginPinShortHold    time.Duration             `yaml:"origin_pin_short_hold"`
	OriginPinsOrigins     []originpins.OriginConfig `yaml:"origin_pins_origins"`
}

func NewDefaultConfig() Config {
	return Config{
		Mode:                   ModeLegacy,
		AllowedMediaFamilies:   []string{"video"},
		AllowedContentTypes:    []string{"movie", "tv_show"},
		GameSaveFilesThreshold: 8192,
		BatchSize:              32,
		BatchLinger:            25 * time.Millisecond,
		Workers:                2,
		QueueCapacity:          1024,
		RetryQueueCapacity:     4096,
		MaxRetries:             3,
		TelemetrySinkDir:       "",
		TelemetryMaxBytes:      2 * 1024 * 1024 * 1024, // 2 GiB
		SkipApplicationJSON:    true,
		OpenLibraryEnabled:     false,
		OpenLibraryBaseURL:     "",
		OriginPinningEnabled:   false,
		OriginPinShortHold:     originpins.DefaultShortHoldTTL,
	}
}

func (c Config) EffectiveAllowedContentTypes() []string {
	if len(c.AllowedContentTypes) == 0 {
		return []string{"movie", "tv_show"}
	}
	return c.AllowedContentTypes
}

func (c Config) EffectiveGameSaveFilesThreshold() uint {
	if c.GameSaveFilesThreshold == 0 {
		return 8192
	}
	if c.GameSaveFilesThreshold > 32768 {
		return 32768
	}
	return c.GameSaveFilesThreshold
}

func (c Config) IsMappedOnly() bool {
	return strings.EqualFold(strings.TrimSpace(c.Mode), ModeMappedOnly)
}

func (c Config) EffectiveBatchSize() int {
	if c.BatchSize <= 0 {
		return 32
	}
	if c.BatchSize > 32 {
		return 32
	}
	return c.BatchSize
}

func (c Config) EffectiveBatchLinger() time.Duration {
	if c.BatchLinger <= 0 {
		return 25 * time.Millisecond
	}
	return c.BatchLinger
}

func (c Config) EffectiveWorkers() int {
	if c.Workers <= 0 {
		return 2
	}
	if c.Workers > 16 {
		return 16
	}
	return c.Workers
}

func (c Config) EffectiveRetryCapacity() int {
	if c.RetryQueueCapacity <= 0 {
		return 4096
	}
	return c.RetryQueueCapacity
}

func (c Config) EffectiveMaxRetries() int {
	if c.MaxRetries <= 0 {
		return 3
	}
	return c.MaxRetries
}
