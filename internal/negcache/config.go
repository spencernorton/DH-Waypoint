// Package negcache provides a compact, fixed-capacity, disk-backed negative
// infohash cache for pre-database admission pipelines.
//
// Storing rejected and unmapped hashes in a bounded 8-way set-associative
// mmap table prevents repeated BEP-9 metadata fetches and processor calls for
// known-ineligible swarms without keeping tens of millions of dead rows in
// PostgreSQL.
package negcache

import "time"

// Config controls the negative hash cache.
// Registered as "negcache" on configfx; env prefix NEGCACHE_*.
type Config struct {
	// Enabled turns on negative hash caching in crawler triage and admission.
	Enabled bool `yaml:"enabled"`

	// Path is the on-disk file backing the mmap hash table. When empty and
	// Enabled is true, an in-memory backing slice is used (for ephemeral/test runs).
	Path string `yaml:"path"`

	// MaxEntries bounds total slot capacity (rounded up to a multiple of 8).
	// 25,000,000 slots occupy ~600 MiB on disk with zero Go heap objects.
	MaxEntries uint64 `yaml:"max_entries"`

	// RejectTTL is the expiry duration for deterministic or policy rejections
	// (name policy, non-media, unsafe payload, adult, junk/malware, non-English, scope).
	RejectTTL time.Duration `yaml:"reject_ttl"`

	// UnmappedTTL is the shorter expiry duration for torrents that passed safety
	// and language checks but could not be mapped to a canonical catalog entity,
	// allowing periodic re-evaluation as external catalogs expand.
	UnmappedTTL time.Duration `yaml:"unmapped_ttl"`
}

// NewDefaultConfig returns the inert default configuration (disabled).
func NewDefaultConfig() Config {
	return Config{
		Enabled:     false,
		Path:        "",
		MaxEntries:  25_000_000,
		RejectTTL:   90 * 24 * time.Hour,
		UnmappedTTL: 14 * 24 * time.Hour,
	}
}
