// Package originpins implements cryptographic origin-pinning, hybrid & piece-hash
// file-tree verification, graduated mutation/kill-switch handling, and domain-pinned
// canonical polling for opt-in member-only PC game admission (game_pc).
package originpins

import (
	"context"
	"time"
)

// Pin status values matching the origin_pins table CHECK constraint.
const (
	StatusActive      = "active"
	StatusQuarantined = "quarantined"
	StatusRevoked     = "revoked"
)

// MatchMethod identifies how an incoming torrent matched an active origin pin.
const (
	MatchMethodExactInfoHash = "exact_info_hash"
	MatchMethodPieceTree     = "piece_tree_match"
)

// Disposition is the fail-closed admission verdict for a game_pc candidate.
type Disposition string

const (
	// DispositionMatched means the torrent cryptographically matched an active,
	// enabled origin_pins row (every present v1/v2 family + exact file tree).
	DispositionMatched Disposition = "matched"

	// DispositionShortHold means the torrent claims a configured origin whose
	// official post has not yet been observed by a fresh canonical poll.
	// Callers MUST apply only a short 2-6h NegCache TTL and trigger a bounded
	// poll — never a 90-day poison!
	DispositionShortHold Disposition = "short_hold"

	// DispositionImpersonated means a fresh successful canonical poll confirmed
	// the claimed origin's official post exists with a different hash/tree.
	// Callers MUST hard-block as junk_malware.
	DispositionImpersonated Disposition = "impersonated_origin"

	// DispositionHybridMismatch means an incoming hybrid (v1+v2) torrent matched
	// a v1-only pin or mismatched v2 hashes/roots — fail-closed hold/block.
	DispositionHybridMismatch Disposition = "hybrid_mismatch"

	// DispositionQuarantinedOrRevoked means the matched pin is quarantined or
	// revoked, or origin_enabled is false (whole-origin kill switch tripped).
	DispositionQuarantinedOrRevoked Disposition = "quarantined_or_revoked"

	// DispositionUnverified means the torrent has no match to any trusted pinned
	// origin and claims no configured origin. Unverified PC games MUST NEVER
	// publish regardless of age.
	DispositionUnverified Disposition = "unverified"
)

const (
	DefaultShortHoldTTL        = 4 * time.Hour
	MinShortHoldTTL            = 2 * time.Hour
	MaxShortHoldTTL            = 6 * time.Hour
	DefaultPollFreshnessWindow = 6 * time.Hour
)

// OriginPin models an append-only row in PostgreSQL `origin_pins`.
type OriginPin struct {
	ID                      int64
	OriginID                string
	CanonicalURL            string
	ReleaseSlug             string
	InfoHashV1              []byte // 20 bytes or nil
	InfoHashV2              []byte // 32 bytes or nil
	PieceLength             int64  // > 0 when piece/Merkle verification data is pinned
	PiecesDigest            string // "sha256:<64-hex>" or ""
	V2FileRoots             map[string]string
	CanonicalFileTreeDigest string // "sha256:<64-hex>" (exact sorted non-padding path+size digest)
	ContentMatchDigest      string // "sha256:<64-hex>" binding pieceLength + piecesDigest + v2FileRoots + treeDigest
	FirstSeenUTC            time.Time
	LastSeenUTC             time.Time
	Status                  string // active | quarantined | revoked
	OriginEnabled           bool
	Signature               string // hex-encoded Ed25519 signature over CanonicalSigningPayload
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// OriginConfig declares an operator-configured trusted canonical origin.
type OriginConfig struct {
	OriginID    string   `yaml:"origin_id"`
	AllowedHost string   `yaml:"allowed_host"`
	FeedURL     string   `yaml:"feed_url"`
	ClaimTokens []string `yaml:"claim_tokens"`
	Enabled     bool     `yaml:"enabled"`
}

// PollRun records the latest canonical poll attempt, authoritative origin
// kill-switch status, and success timestamps for an origin.
type PollRun struct {
	OriginID             string
	CanonicalHost        string
	OriginEnabled        bool
	LastAttemptUTC       time.Time
	LastSuccessUTC       time.Time
	LastError            string
	ConsecutiveMutations int
	UpdatedAt            time.Time
}

// PollBatchReport summarizes mutations and kill-switch actions taken during RecordPollBatch.
type PollBatchReport struct {
	InsertedCount      int
	RefreshedCount     int
	QuarantinedSlugs   []string
	KillSwitchTripped  bool
	OriginStillDisabled bool
}

// VerifyResult captures the outcome of verifying a DHT torrent against origin_pins.
type VerifyResult struct {
	Disposition         Disposition
	Pin                 *OriginPin
	MatchMethod         string
	MatchDigest         string
	OriginID            string
	CheckedAt           time.Time
	ProvenanceLabel     string
	Detail              string
	HoldTTL             time.Duration
	TriggerPollOriginID string
}

// LookupQuery bundles all cryptographic keys extracted from a ValidatedInfo.
type LookupQuery struct {
	InfoHashV1              []byte
	InfoHashV2              []byte
	PiecesDigest            string
	CanonicalFileTreeDigest string
	ContentMatchDigest      string
}

// Store abstracts persistence for origin_pins, origin_poll_runs, and origin_pin_holds.
type Store interface {
	FindCandidatePins(ctx context.Context, q LookupQuery) ([]OriginPin, error)
	FindPinsByOriginSlug(ctx context.Context, originID, releaseSlug string) ([]OriginPin, error)
	GetPollRun(ctx context.Context, originID string) (*PollRun, error)
	RecordOrGetHoldFirstSeen(ctx context.Context, infoHash []byte, originID, releaseSlug string, now time.Time) (time.Time, error)
	ClearHold(ctx context.Context, infoHash []byte) error
	RecordPollBatch(ctx context.Context, originID, canonicalHost string, polledAt time.Time, observed []OriginPin) (PollBatchReport, error)
	RecordPollAnomaly(ctx context.Context, originID, canonicalHost string, attemptedAt time.Time, errMsg string, tripKillSwitch bool) error
	RevokePin(ctx context.Context, pinID int64) error
	TripOriginKillSwitch(ctx context.Context, originID string) error
}
