package originpins

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
)

// VerifyTorrentAgainstPin evaluates a single incoming DHT ValidatedInfo against
// one origin_pins row under strict P1-4 cryptographic invariants:
//   - Optional Ed25519 signature verification (fail closed when pubKey is set).
//   - Pin must be status='active' and origin_enabled=true.
//   - Strict hash-family parity between incoming torrent and pin:
//       * Hybrid torrent (v1+v2) requires a hybrid pin matching BOTH v1 and v2.
//       * V1-only torrent requires a matching v1 exact info_hash OR a v1-only pin
//         matching piece_length + pieces_digest + exact canonical_file_tree_digest.
//       * Pure-v2 torrent requires a matching v2 exact info_hash OR a v2-only pin
//         matching piece_length + v2_file_roots + exact canonical_file_tree_digest.
//   - Exact `(path, size)` canonical_file_tree_digest equality with zero extra
//     files and zero dual-path / spoofed-padding discrepancies.
//   - Content-match returns a torrent-bound digest (`ComputeBoundContentMatchDigest`)
//     tied to `(content_match_digest, info_hash, info_hash_v2)` matching PG SQL.
func VerifyTorrentAgainstPin(
	validated metainfo.ValidatedInfo,
	pin OriginPin,
	pubKey ed25519.PublicKey,
) (Disposition, string, string, string) {
	treeDigest, err := ComputeCanonicalFileTreeDigest(validated)
	if err != nil {
		if errors.Is(err, ErrHybridTreeMismatch) {
			return DispositionHybridMismatch, "", "", "hybrid_file_tree_mismatch"
		}
		return DispositionUnverified, "", "", "invalid_file_tree"
	}

	var v1, v2 []byte
	if validated.Identities.V1 != nil {
		v1 = validated.Identities.V1.Bytes()
	}
	if validated.Identities.V2 != nil {
		v2 = validated.Identities.V2.Bytes()
	}
	hasV1 := len(v1) == 20
	hasV2 := len(v2) == 32
	if !hasV1 && !hasV2 {
		return DispositionUnverified, "", "", "missing_info_hash"
	}
	canonicalIH := validated.Identities.Canonical().Bytes()

	piecesDigest := ComputePiecesDigest(validated)
	v2Roots := ComputeV2FileRoots(validated)
	if hasV2 && len(v2Roots) == 0 {
		return DispositionUnverified, "", "", "invalid_v2_file_roots"
	}
	contentDigest := ComputeContentMatchDigest(validated.Info.PieceLength, piecesDigest, v2Roots, treeDigest)

	v1Exact := hasV1 && len(pin.InfoHashV1) == 20 && bytes.Equal(v1, pin.InfoHashV1)
	v2Exact := hasV2 && len(pin.InfoHashV2) == 32 && bytes.Equal(v2, pin.InfoHashV2)
	v1PieceMatch := hasV1 &&
		piecesDigest != "" &&
		pin.PiecesDigest != "" &&
		pin.PieceLength > 0 &&
		validated.Info.PieceLength == pin.PieceLength &&
		ctEqual(strings.ToLower(piecesDigest), strings.ToLower(strings.TrimSpace(pin.PiecesDigest)))
	v2RootsMatch := hasV2 &&
		len(v2Roots) > 0 &&
		len(pin.V2FileRoots) > 0 &&
		pin.PieceLength > 0 &&
		validated.Info.PieceLength == pin.PieceLength &&
		ctEqual(HashV2FileRoots(v2Roots), HashV2FileRoots(pin.V2FileRoots))

	if !v1Exact && !v2Exact && !v1PieceMatch && !v2RootsMatch {
		return DispositionUnverified, "", "", "no_hash_match"
	}

	// Pin corresponds to this torrent; enforce signature & active/enabled status first.
	if err := VerifyPinSignature(pin, pubKey); err != nil {
		return DispositionQuarantinedOrRevoked, "", "", "invalid_pin_signature"
	}
	if pin.Status != StatusActive || !pin.OriginEnabled {
		return DispositionQuarantinedOrRevoked, "", "", "pin_revoked_quarantined_or_origin_disabled"
	}

	// Enforce exact canonical file tree equality (zero extra files, identical paths & sizes).
	if pin.CanonicalFileTreeDigest == "" || !ctEqual(treeDigest, strings.TrimSpace(pin.CanonicalFileTreeDigest)) {
		return DispositionHybridMismatch, "", "", "canonical_file_tree_mismatch"
	}

	boundContentDigest := ComputeBoundContentMatchDigest(contentDigest, canonicalIH, v2)

	// Hybrid torrent (v1+v2): requires BOTH v1 and v2 to match on the pin!
	if hasV1 && hasV2 {
		if v1Exact && v2Exact {
			return DispositionMatched, MatchMethodExactInfoHash, ComputeExactInfoHashMatchDigest(v1, v2, treeDigest), "exact_hybrid_info_hash"
		}
		if v1PieceMatch && v2RootsMatch && contentDigest != "" && boundContentDigest != "" && ctEqual(contentDigest, strings.TrimSpace(pin.ContentMatchDigest)) {
			return DispositionMatched, MatchMethodPieceTree, boundContentDigest, "exact_hybrid_piece_tree"
		}
		return DispositionHybridMismatch, "", "", "hybrid_pin_family_mismatch"
	}

	// V1-only torrent: requires exact v1 info_hash match OR v1-only pin content match
	// (a hybrid pin requires a hybrid torrent; stripping v2 fails closed).
	if hasV1 {
		if v1Exact {
			return DispositionMatched, MatchMethodExactInfoHash, ComputeExactInfoHashMatchDigest(v1, nil, treeDigest), "exact_v1_info_hash"
		}
		if v1PieceMatch && len(pin.V2FileRoots) == 0 && contentDigest != "" && boundContentDigest != "" && ctEqual(contentDigest, strings.TrimSpace(pin.ContentMatchDigest)) {
			return DispositionMatched, MatchMethodPieceTree, boundContentDigest, "exact_v1_piece_tree"
		}
		return DispositionHybridMismatch, "", "", "v1_pin_family_or_content_mismatch"
	}

	// Pure-v2 torrent: requires exact v2 info_hash match OR v2-only pin content match.
	if v2Exact {
		return DispositionMatched, MatchMethodExactInfoHash, ComputeExactInfoHashMatchDigest(nil, v2, treeDigest), "exact_v2_info_hash"
	}
	if v2RootsMatch && strings.TrimSpace(pin.PiecesDigest) == "" && contentDigest != "" && boundContentDigest != "" && ctEqual(contentDigest, strings.TrimSpace(pin.ContentMatchDigest)) {
		return DispositionMatched, MatchMethodPieceTree, boundContentDigest, "exact_v2_merkle_tree"
	}
	return DispositionHybridMismatch, "", "", "v2_pin_family_or_content_mismatch"
}

func ctEqual(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Verifier resolves incoming game_pc candidates against origin_pins,
// origin_poll_runs, and origin_pin_holds under P1-4 and P1-5 race-safe rules.
type Verifier struct {
	Store               Store
	Origins             []OriginConfig
	PubKey              ed25519.PublicKey
	ShortHoldTTL        time.Duration
	PollFreshnessWindow time.Duration
	// OnDemandPoll optionally triggers a bounded asynchronous canonical poll
	// when a claimed origin release is not yet observed.
	OnDemandPoll func(ctx context.Context, originID string)
	// PollCooldown bounds how often OnDemandPoll is triggered per originID.
	PollCooldown time.Duration

	pollMu      sync.Mutex
	lastTrigger map[string]time.Time
}

func (v *Verifier) effectiveShortHoldTTL() time.Duration {
	if v.ShortHoldTTL < MinShortHoldTTL || v.ShortHoldTTL > MaxShortHoldTTL {
		return DefaultShortHoldTTL
	}
	return v.ShortHoldTTL
}

func (v *Verifier) effectiveFreshnessWindow() time.Duration {
	if v.PollFreshnessWindow <= 0 {
		return DefaultPollFreshnessWindow
	}
	return v.PollFreshnessWindow
}

// Verify implements the complete PC game admission disposition matrix.
// now is the current evaluation timestamp; for claimed unpinned releases,
// origin_pin_holds preserves the original first_seen_utc across short-hold
// re-evaluations so fresh canonical polls succeeding after initial observation
// cleanly transition impersonators into DispositionImpersonated.
func (v *Verifier) Verify(
	ctx context.Context,
	validated metainfo.ValidatedInfo,
	torrentName string,
	now time.Time,
) (VerifyResult, error) {
	if v == nil || v.Store == nil {
		return VerifyResult{Disposition: DispositionUnverified, Detail: "origin_store_unconfigured"}, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()

	treeDigest, err := ComputeCanonicalFileTreeDigest(validated)
	if err != nil {
		if errors.Is(err, ErrHybridTreeMismatch) {
			return VerifyResult{Disposition: DispositionHybridMismatch, Detail: "hybrid_file_tree_mismatch"}, nil
		}
		return VerifyResult{Disposition: DispositionUnverified, Detail: "invalid_file_tree"}, nil
	}

	var v1, v2 []byte
	if validated.Identities.V1 != nil {
		v1 = validated.Identities.V1.Bytes()
	}
	if validated.Identities.V2 != nil {
		v2 = validated.Identities.V2.Bytes()
	}
	canonicalIH := validated.Identities.Canonical().Bytes()
	piecesDigest := ComputePiecesDigest(validated)
	v2Roots := ComputeV2FileRoots(validated)
	contentDigest := ComputeContentMatchDigest(validated.Info.PieceLength, piecesDigest, v2Roots, treeDigest)

	candidates, err := v.Store.FindCandidatePins(ctx, LookupQuery{
		InfoHashV1:              v1,
		InfoHashV2:              v2,
		PiecesDigest:            piecesDigest,
		CanonicalFileTreeDigest: treeDigest,
		ContentMatchDigest:      contentDigest,
	})
	if err != nil {
		return VerifyResult{}, err
	}

	var sawHybridMismatch *VerifyResult
	var sawRevoked *VerifyResult
	for i := range candidates {
		pin := candidates[i]
		disp, method, matchDigest, detail := VerifyTorrentAgainstPin(validated, pin, v.PubKey)
		switch disp {
		case DispositionMatched:
			_ = v.Store.ClearHold(ctx, canonicalIH)
			pinCopy := pin
			checkedAt := pin.LastSeenUTC
			if checkedAt.IsZero() {
				checkedAt = pin.FirstSeenUTC
			}
			return VerifyResult{
				Disposition:     DispositionMatched,
				Pin:             &pinCopy,
				MatchMethod:     method,
				MatchDigest:     matchDigest,
				OriginID:        pin.OriginID,
				CheckedAt:       checkedAt.UTC(),
				ProvenanceLabel: FormatProvenanceLabel(pin.OriginID, checkedAt),
				Detail:          detail,
			}, nil
		case DispositionHybridMismatch:
			if sawHybridMismatch == nil {
				pinCopy := pin
				sawHybridMismatch = &VerifyResult{
					Disposition: DispositionHybridMismatch,
					Pin:         &pinCopy,
					OriginID:    pin.OriginID,
					Detail:      detail,
				}
			}
		case DispositionQuarantinedOrRevoked:
			if sawRevoked == nil {
				pinCopy := pin
				sawRevoked = &VerifyResult{
					Disposition: DispositionQuarantinedOrRevoked,
					Pin:         &pinCopy,
					OriginID:    pin.OriginID,
					Detail:      detail,
				}
			}
		}
	}
	if sawHybridMismatch != nil {
		return *sawHybridMismatch, nil
	}
	if sawRevoked != nil {
		return *sawRevoked, nil
	}

	// No hash/tree match. Check if the torrent claims a configured trusted origin.
	claimedOrigin, ok := v.detectClaimedOrigin(torrentName)
	if !ok {
		return VerifyResult{
			Disposition: DispositionUnverified,
			Detail:      "no_trusted_origin_pin",
		}, nil
	}

	slug := NormalizeReleaseSlug(torrentName)
	if slug == "" {
		return VerifyResult{
			Disposition:         DispositionShortHold,
			OriginID:            claimedOrigin.OriginID,
			Detail:              "claimed_origin_unparseable_slug",
			HoldTTL:             v.effectiveShortHoldTTL(),
			TriggerPollOriginID: claimedOrigin.OriginID,
		}, nil
	}

	// Persist/recover the candidate's original first_seen_utc so re-evaluation
	// after a short hold compares canonical polls against the original observation
	// time rather than always comparing against `now`.
	firstSeen, err := v.Store.RecordOrGetHoldFirstSeen(ctx, canonicalIH, claimedOrigin.OriginID, slug, now)
	if err != nil {
		return VerifyResult{}, err
	}

	// P1-5: NEVER poison a brand-new claimed release into 90-day NegCache before
	// a fresh successful canonical poll confirms the official post exists with a
	// different hash/tree!
	pollRun, err := v.Store.GetPollRun(ctx, claimedOrigin.OriginID)
	if err != nil {
		return VerifyResult{}, err
	}
	pollIsFresh := pollRun != nil &&
		!pollRun.LastSuccessUTC.IsZero() &&
		!pollRun.LastSuccessUTC.Before(firstSeen.Truncate(time.Second)) &&
		now.Sub(pollRun.LastSuccessUTC) <= v.effectiveFreshnessWindow()

	if !pollIsFresh {
		v.maybeTriggerPoll(ctx, claimedOrigin.OriginID)
		return VerifyResult{
			Disposition:         DispositionShortHold,
			OriginID:            claimedOrigin.OriginID,
			Detail:              "claimed_origin_poll_pending",
			HoldTTL:             v.effectiveShortHoldTTL(),
			TriggerPollOriginID: claimedOrigin.OriginID,
		}, nil
	}

	// A fresh successful canonical poll completed at/after firstSeen. Check if the
	// official post for this release_slug exists with a different hash/tree.
	slugPins, err := v.Store.FindPinsByOriginSlug(ctx, claimedOrigin.OriginID, slug)
	if err != nil {
		return VerifyResult{}, err
	}
	for _, sp := range slugPins {
		if sp.Status == StatusActive && sp.OriginEnabled {
			_ = v.Store.ClearHold(ctx, canonicalIH)
			return VerifyResult{
				Disposition: DispositionImpersonated,
				OriginID:    claimedOrigin.OriginID,
				Detail:      "impersonated_origin_hash_mismatch",
			}, nil
		}
	}

	// Fresh poll succeeded, but the official post is not yet published on the
	// canonical origin — short hold (2-6h), NOT 90-day impersonation.
	return VerifyResult{
		Disposition:         DispositionShortHold,
		OriginID:            claimedOrigin.OriginID,
		Detail:              "claimed_origin_post_not_observed",
		HoldTTL:             v.effectiveShortHoldTTL(),
		TriggerPollOriginID: claimedOrigin.OriginID,
	}, nil
}

func (v *Verifier) detectClaimedOrigin(torrentName string) (OriginConfig, bool) {
	lowerName := strings.ToLower(strings.TrimSpace(torrentName))
	if lowerName == "" {
		return OriginConfig{}, false
	}
	for _, oc := range v.Origins {
		if !oc.Enabled || strings.TrimSpace(oc.OriginID) == "" {
			continue
		}
		for _, tok := range oc.ClaimTokens {
			clean := strings.ToLower(strings.TrimSpace(tok))
			if clean == "" {
				continue
			}
			if matchesClaimToken(lowerName, clean) {
				return oc, true
			}
		}
	}
	return OriginConfig{}, false
}

// matchesClaimToken matches a claim token at non-alphanumeric boundaries so
// short tokens cannot accidentally match inside unrelated words.
func matchesClaimToken(haystack, token string) bool {
	offset := 0
	for {
		idx := strings.Index(haystack[offset:], token)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(token)
		leftOK := start == 0 || !isASCIIAlnum(haystack[start-1])
		rightOK := end == len(haystack) || !isASCIIAlnum(haystack[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func (v *Verifier) maybeTriggerPoll(ctx context.Context, originID string) {
	if v.OnDemandPoll == nil || originID == "" {
		return
	}
	cooldown := v.PollCooldown
	if cooldown <= 0 {
		cooldown = 2 * time.Minute
	}
	now := time.Now()
	v.pollMu.Lock()
	if v.lastTrigger == nil {
		v.lastTrigger = make(map[string]time.Time)
	}
	if prev, ok := v.lastTrigger[originID]; ok && now.Sub(prev) < cooldown {
		v.pollMu.Unlock()
		return
	}
	v.lastTrigger[originID] = now
	v.pollMu.Unlock()

	v.OnDemandPoll(ctx, originID)
}
