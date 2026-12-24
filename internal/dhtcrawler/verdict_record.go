package dhtcrawler

import (
	"context"

	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/verdicts"
)

// Verdict dual-write for crawler ban-check rejections (blocking). Pre-fetch
// CSAM blocklist rejects intentionally do NOT write raw infohashes to
// torrent_verdict_state or torrent_verdict_events: the blocklist is one-way
// double-hashed so it cannot be turned into a plaintext raw-infohash catalog
// in PostgreSQL, and csamblocklist already enforces pre-fetch rejection on
// every discovery and egress path.

// recordVerdict best-effort writes one blacklisted verdict. Nil-safe.
func (c *crawler) recordVerdict(ctx context.Context, hash protocol.InfoHash, mechanism, reason string, evidence []byte) {
	if c.verdicts == nil {
		return
	}
	if err := c.verdicts.Record(ctx, verdicts.Event{
		InfoHash:  hash.Bytes(),
		Verdict:   verdicts.VerdictBlacklisted,
		Mechanism: mechanism,
		Reason:    reason,
		Evidence:  evidence,
	}); err != nil {
		c.logger.Warnw("crawler verdict record", "mechanism", mechanism, "err", err)
	}
}

// banCheckEvidence labels a ban-check rejection: an empty name, a tiny size or
// invalid text in the fetched info dictionary. None of those is a CSAM match,
// so these events never carry the csam mechanism or label.
var banCheckEvidence = []byte(`{"source":"ban_check"}`)

// recordBlockingVerdict records a blocking blacklist for a ban-check
// rejection. The hash is remembered and not fetched again; nothing is removed.
func (c *crawler) recordBlockingVerdict(ctx context.Context, hash protocol.InfoHash) {
	c.recordVerdict(ctx, hash, verdicts.MechanismBlocking, "ban check failed; not fetched again", banCheckEvidence)
}
