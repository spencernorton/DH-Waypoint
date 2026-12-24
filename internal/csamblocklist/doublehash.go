package csamblocklist

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/protocol"
)

// DoubleHashLen is the byte length of a double-hash digest (SHA-256
// output size).
const DoubleHashLen = sha256.Size

// DoubleHash is the canonical CSAM-blocklist hash function:
// SHA-256 of the raw complete torrent identity bytes (20-byte SHA-1 or 32-byte SHA-256). The result is
// one-way — there is no algorithmically-feasible way to recover the
// underlying torrent infohash from the SHA-256 digest, which is the
// privacy property that makes a public blocklist non-useful as a
// CSAM directory.
//
// This function is the only encoding the wire format uses. Feeds
// MUST publish digests as the lowercase hex of this 32-byte output.
// Any feed using a different hash function (e.g. SHA-1 of SHA-1, or
// SHA-256 of the hex string of the infohash) will not match.
func DoubleHash(infoHash protocol.InfoHash) [DoubleHashLen]byte {
	return sha256.Sum256(infoHash.Bytes())
}

// DoubleHashHex returns the lowercase 64-character hex encoding of
// the double-hash. This is the on-the-wire and on-disk format.
func DoubleHashHex(infoHash protocol.InfoHash) string {
	d := DoubleHash(infoHash)
	return hex.EncodeToString(d[:])
}

// ParseDoubleHashHex decodes a 64-character lowercase hex string into
// a digest. Whitespace is trimmed; empty strings and any non-64-char
// non-hex inputs are rejected.
//
// The strict length check exists because feeds may inadvertently
// publish SHA-1 infohashes (40 hex) or some other size; we want a
// clear error rather than silently mis-keying the bloom filter.
func ParseDoubleHashHex(s string) ([DoubleHashLen]byte, error) {
	var out [DoubleHashLen]byte
	s = strings.TrimSpace(s)
	if s == "" {
		return out, errors.New("csamblocklist: empty double-hash")
	}
	if len(s) != DoubleHashLen*2 {
		return out, errors.New("csamblocklist: double-hash must be exactly 64 lowercase hex chars (SHA-256)")
	}
	// Reject uppercase to keep the wire format canonical — easier
	// matching on dedup, easier sanity-checks on operator-managed
	// feeds.
	if strings.ToLower(s) != s {
		return out, errors.New("csamblocklist: double-hash must be lowercase hex")
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return out, errors.New("csamblocklist: invalid hex in double-hash")
	}
	copy(out[:], b)
	return out, nil
}

// ExpandIdentities returns every deduplicated complete and 160-bit wire
// identity for a torrent (V1, V2, V2[:20] wire ID, plus any extra hashes and
// their wire IDs). Centralizing expansion prevents v2/hybrid mismatches between
// pre-fetch wire-only gates, post-fetch validation, /import, Stage 0, and local
// observation persistence.
func ExpandIdentities(ids protocol.TorrentIdentities, extra ...protocol.InfoHash) []protocol.InfoHash {
	out := make([]protocol.InfoHash, 0, 4+len(extra))
	add := func(h protocol.InfoHash) {
		if h == (protocol.InfoHash{}) {
			return
		}
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
		wire := protocol.InfoHashV1(h.WireID())
		if !slices.Contains(out, wire) {
			out = append(out, wire)
		}
	}
	if ids.V1 != nil {
		add(*ids.V1)
	}
	if ids.V2 != nil {
		add(*ids.V2)
	}
	for _, h := range extra {
		add(h)
	}
	return out
}

// IsCanonicalExclusionReason matches ONLY the documented canonical CSAM
// exclusion codes permitted to trigger local CSAM blocklist persistence.
// Operational, error, or negated strings (such as "csam_check_unavailable" or
// "csam_safe") intentionally do NOT match.
func IsCanonicalExclusionReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "csam", "csam_content", "csam_exploitation", "csam_violation", "csam_match", "csam_blocked",
		"csam_detected", "csem", "csae",
		"child_abuse", "child_exploitation", "child_sexual_abuse", "child_sexual_exploitation",
		"underage_sexual", "underage_sexual_content":
		return true
	default:
		return false
	}
}

// IsTelemetrySensitiveExclusionReason is a fail-safe privacy guard for offline
// telemetry taps and audit logs: any exclusion reason mentioning CSAM or
// child-exploitation terminology suppresses emission even when it is not one
// of the strict canonical codes that write to csam_local_observations.
func IsTelemetrySensitiveExclusionReason(reason string) bool {
	r := strings.ToLower(strings.TrimSpace(reason))
	if r == "" {
		return false
	}
	if IsCanonicalExclusionReason(r) {
		return true
	}
	for _, needle := range []string{
		"csam", "csem", "csae",
		"child_abuse", "child_exploitation", "child_sexual", "underage_sexual",
		"child abuse", "child exploitation", "child sexual", "underage sexual",
	} {
		if strings.Contains(r, needle) {
			return true
		}
	}
	return false
}
