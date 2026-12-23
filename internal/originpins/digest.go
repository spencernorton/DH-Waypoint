package originpins

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
)

var (
	ErrInvalidPinSignature = errors.New("originpins: invalid or missing Ed25519 signature")
	ErrEmptyFileTree       = errors.New("originpins: empty, dual-path, or unsafe file tree")
	ErrHybridTreeMismatch  = errors.New("originpins: hybrid v1/v2 file tree mismatch")
)

type canonicalFileEntry struct {
	path string
	size int64
}

// ComputeCanonicalFileTreeDigest computes a deterministic length-prefixed SHA-256
// over every non-padding (path, size) entry in validated:
//   - Rejects unsafe attributes (symlinks / execute flags / control chars).
//   - Rejects dual-path tampering (`path` vs `path.utf-8` or `name` vs `name.utf-8`).
//   - Validates v1 padding strictly with BEP 47 alignment (`model.IsValidPaddingFile`)
//     and fails closed on any spoofed `attr:"p"` entry.
//   - Forbids all padding markers inside v2 `file tree` (BEP 52).
//   - On hybrid v1+v2 torrents, independently collects both v1 and v2 trees and
//     verifies exact 1-to-1 equality (zero extra files, identical paths and sizes).
func ComputeCanonicalFileTreeDigest(validated metainfo.ValidatedInfo) (string, error) {
	if validated.HasUnsafeFileAttributes() {
		return "", ErrEmptyFileTree
	}
	primary, err := collectPrimaryFiles(validated)
	if err != nil {
		return "", err
	}
	if validated.Identities.V1 != nil && validated.Identities.V2 != nil {
		v1Files, err := collectV1NonPaddingFiles(validated.Info)
		if err != nil {
			return "", err
		}
		if !slices.Equal(primary, v1Files) {
			return "", ErrHybridTreeMismatch
		}
	}
	return hashCanonicalEntries(primary), nil
}

func collectPrimaryFiles(validated metainfo.ValidatedInfo) ([]canonicalFileEntry, error) {
	info := validated.Info
	if info.Name != "" && info.NameUtf8 != "" && info.Name != info.NameUtf8 {
		return nil, ErrEmptyFileTree
	}
	// Pure v1 or non-v2 path delegates to strict v1 collection (which enforces
	// BEP 47 offset-aligned padding and dual-path equality).
	if validated.Identities.V2 == nil {
		return collectV1NonPaddingFiles(info)
	}
	// v2 / hybrid primary tree: BEP 52 forbids padding files inside `file tree`.
	if len(validated.Files) == 0 {
		return nil, ErrEmptyFileTree
	}
	entries := make([]canonicalFileEntry, 0, len(validated.Files))
	for _, f := range validated.Files {
		if len(f.Path) > 0 && len(f.PathUtf8) > 0 && !slices.Equal(f.Path, f.PathUtf8) {
			return nil, ErrEmptyFileTree
		}
		parts := f.BestPath()
		if strings.ContainsAny(f.Attr, "pP") || model.HasPaddingMarker(f.Attr, parts) {
			return nil, ErrEmptyFileTree
		}
		p := canonicalJoinPath(parts)
		if p == "" || f.Length < 0 {
			return nil, ErrEmptyFileTree
		}
		entries = append(entries, canonicalFileEntry{path: p, size: f.Length})
	}
	if len(entries) == 0 {
		return nil, ErrEmptyFileTree
	}
	sortCanonicalEntries(entries)
	return entries, nil
}

func collectV1NonPaddingFiles(info metainfo.Info) ([]canonicalFileEntry, error) {
	if info.Name != "" && info.NameUtf8 != "" && info.Name != info.NameUtf8 {
		return nil, ErrEmptyFileTree
	}
	if len(info.Files) == 0 {
		if strings.ContainsAny(info.Attr, "pP") {
			return nil, ErrEmptyFileTree
		}
		name := canonicalJoinPath([]string{info.BestName()})
		if name == "" || info.Length < 0 {
			return nil, ErrEmptyFileTree
		}
		return []canonicalFileEntry{{path: name, size: info.Length}}, nil
	}
	entries := make([]canonicalFileEntry, 0, len(info.Files))
	var v1Offset int64
	for f := range info.UpvertedV1Files() {
		if f.Length < 0 {
			return nil, ErrEmptyFileTree
		}
		if len(f.Path) > 0 && len(f.PathUtf8) > 0 && !slices.Equal(f.Path, f.PathUtf8) {
			return nil, ErrEmptyFileTree
		}
		parts := f.BestPath()
		claimsPadding := strings.ContainsAny(f.Attr, "pP") ||
			model.HasPaddingMarker(f.Attr, parts) ||
			(len(f.Path) > 0 && model.HasPaddingMarker(f.Attr, f.Path))
		if claimsPadding {
			if !model.IsValidPaddingFile(f.Attr, parts, f.Length, v1Offset, info.PieceLength, len(f.SymlinkPath) > 0) {
				return nil, ErrEmptyFileTree
			}
			v1Offset += f.Length
			continue
		}
		p := canonicalJoinPath(parts)
		if p == "" {
			return nil, ErrEmptyFileTree
		}
		entries = append(entries, canonicalFileEntry{path: p, size: f.Length})
		v1Offset += f.Length
	}
	if len(entries) == 0 {
		return nil, ErrEmptyFileTree
	}
	sortCanonicalEntries(entries)
	return entries, nil
}

func sortCanonicalEntries(entries []canonicalFileEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].path != entries[j].path {
			return entries[i].path < entries[j].path
		}
		return entries[i].size < entries[j].size
	})
}

func canonicalJoinPath(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "/\\\x00") {
			return ""
		}
		cleaned = append(cleaned, part)
	}
	return strings.Join(cleaned, "/")
}

func hashCanonicalEntries(entries []canonicalFileEntry) string {
	h := sha256.New()
	_, _ = h.Write([]byte("tree-v1\n"))
	for _, e := range entries {
		_, _ = fmt.Fprintf(h, "%d:%s:%d\n", len(e.path), e.path, e.size)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ComputePiecesDigest hashes the raw v1 concatenated SHA-1 piece array in memory
// (supporting SavePieces=false so raw piece bytes are never persisted to PG).
func ComputePiecesDigest(validated metainfo.ValidatedInfo) string {
	if len(validated.Info.Pieces) == 0 {
		return ""
	}
	sum := sha256.Sum256(validated.Info.Pieces)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ComputeV2FileRoots extracts canonical path -> lower-hex 64-char SHA-256 Merkle
// root for every v2 file. Returns nil for v1-only torrents or if any v2 file
// contains forbidden padding markers or dual-path discrepancies.
func ComputeV2FileRoots(validated metainfo.ValidatedInfo) map[string]string {
	if validated.Identities.V2 == nil {
		return nil
	}
	roots := make(map[string]string, len(validated.Files))
	for _, f := range validated.Files {
		if len(f.Path) > 0 && len(f.PathUtf8) > 0 && !slices.Equal(f.Path, f.PathUtf8) {
			return nil
		}
		parts := f.BestPath()
		if strings.ContainsAny(f.Attr, "pP") || model.HasPaddingMarker(f.Attr, parts) {
			return nil
		}
		p := canonicalJoinPath(parts)
		if p == "" {
			return nil
		}
		if f.PiecesRoot.Ok {
			roots[p] = hex.EncodeToString(f.PiecesRoot.Value[:])
		} else if f.Length == 0 {
			roots[p] = ""
		} else {
			return nil
		}
	}
	if len(roots) == 0 {
		return nil
	}
	return roots
}

// HashV2FileRoots produces a deterministic length-prefixed SHA-256 digest over
// sorted (path, rootHex) pairs, returning "" when v2Roots is empty.
func HashV2FileRoots(v2Roots map[string]string) string {
	if len(v2Roots) == 0 {
		return ""
	}
	keys := make([]string, 0, len(v2Roots))
	for k := range v2Roots {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	_, _ = h.Write([]byte("v2roots-v1\n"))
	for _, k := range keys {
		v := strings.ToLower(strings.TrimSpace(v2Roots[k]))
		_, _ = fmt.Fprintf(h, "%d:%s:%d:%s\n", len(k), k, len(v), v)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ComputeContentMatchDigest binds pieceLength, piecesDigest, canonical v2 file
// roots, and exact canonicalFileTreeDigest into a single deterministic digest.
// Returns "" if treeDigest is missing or no content hashes are present.
func ComputeContentMatchDigest(pieceLength int64, piecesDigest string, v2Roots map[string]string, canonicalFileTreeDigest string) string {
	tree := strings.TrimSpace(canonicalFileTreeDigest)
	pd := strings.ToLower(strings.TrimSpace(piecesDigest))
	v2Digest := HashV2FileRoots(v2Roots)
	if tree == "" || pieceLength <= 0 || (pd == "" && v2Digest == "") {
		return ""
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "content-v1\n%d\n%d:%s\n%d:%s\n%d:%s\n",
		pieceLength,
		len(pd), pd,
		len(v2Digest), v2Digest,
		len(tree), tree,
	)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ComputeBoundContentMatchDigest binds contentMatchDigest to a specific torrent's
// canonical info_hash and optional info_hash_v2 using the exact formula verified
// in PostgreSQL by both `00114` trigger and `serving.Policy`:
//   `'bound-sha256:' || encode(sha256(convert_to(content_match_digest || ':' || hex(info_hash) || ':' || hex(coalesce(info_hash_v2, '')), 'UTF8')), 'hex')`
func ComputeBoundContentMatchDigest(contentMatchDigest string, infoHash, infoHashV2 []byte) string {
	cmd := strings.TrimSpace(contentMatchDigest)
	if cmd == "" || (len(infoHash) != 20 && len(infoHash) != 32) {
		return ""
	}
	raw := cmd + ":" + hex.EncodeToString(infoHash) + ":" + hex.EncodeToString(infoHashV2)
	sum := sha256.Sum256([]byte(raw))
	return "bound-sha256:" + hex.EncodeToString(sum[:])
}

// ComputeExactInfoHashMatchDigest creates an audit receipt digest for exact
// info_hash matches bound to the exact canonical file tree digest.
func ComputeExactInfoHashMatchDigest(v1, v2 []byte, canonicalFileTreeDigest string) string {
	h := sha256.New()
	v1Hex := hex.EncodeToString(v1)
	v2Hex := hex.EncodeToString(v2)
	tree := strings.TrimSpace(canonicalFileTreeDigest)
	_, _ = fmt.Fprintf(h, "infohash-v1\n%d:%s\n%d:%s\n%d:%s\n",
		len(v1Hex), v1Hex,
		len(v2Hex), v2Hex,
		len(tree), tree,
	)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// CanonicalSigningPayload builds the unambiguous domain-separated payload signed
// by Ed25519 for append-only origin_pins rows.
func CanonicalSigningPayload(pin OriginPin) []byte {
	v1Hex := hex.EncodeToString(pin.InfoHashV1)
	v2Hex := hex.EncodeToString(pin.InfoHashV2)
	v2Digest := HashV2FileRoots(pin.V2FileRoots)
	firstSeen := ""
	if !pin.FirstSeenUTC.IsZero() {
		firstSeen = pin.FirstSeenUTC.UTC().Truncate(time.Second).Format(time.RFC3339)
	}
	var b strings.Builder
	b.WriteString("dh-waypoint:origin-pin:v1\n")
	writeField := func(k, v string) {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
		b.WriteByte('\n')
	}
	writeField("origin_id", strings.TrimSpace(pin.OriginID))
	writeField("canonical_url", strings.TrimSpace(pin.CanonicalURL))
	writeField("release_slug", strings.TrimSpace(pin.ReleaseSlug))
	writeField("info_hash_v1", v1Hex)
	writeField("info_hash_v2", v2Hex)
	writeField("piece_length", strconv.FormatInt(pin.PieceLength, 10))
	writeField("pieces_digest", strings.ToLower(strings.TrimSpace(pin.PiecesDigest)))
	writeField("v2_file_roots_digest", v2Digest)
	writeField("canonical_file_tree_digest", strings.TrimSpace(pin.CanonicalFileTreeDigest))
	writeField("content_match_digest", strings.TrimSpace(pin.ContentMatchDigest))
	writeField("first_seen_utc", firstSeen)
	return []byte(b.String())
}

// SignPin signs pin's canonical payload using priv and writes lower-hex signature.
func SignPin(pin *OriginPin, priv ed25519.PrivateKey) error {
	if pin == nil {
		return errors.New("originpins: nil pin")
	}
	if len(priv) != ed25519.PrivateKeySize {
		return errors.New("originpins: invalid Ed25519 private key length")
	}
	sig := ed25519.Sign(priv, CanonicalSigningPayload(*pin))
	pin.Signature = hex.EncodeToString(sig)
	return nil
}

// VerifyPinSignature verifies pin.Signature against pub. Fails closed if pub is
// non-empty and signature is absent, malformed, or invalid.
func VerifyPinSignature(pin OriginPin, pub ed25519.PublicKey) error {
	if len(pub) == 0 {
		return nil
	}
	if len(pub) != ed25519.PublicKeySize {
		return ErrInvalidPinSignature
	}
	sigHex := strings.TrimSpace(pin.Signature)
	if len(sigHex) != ed25519.SignatureSize*2 {
		return ErrInvalidPinSignature
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return ErrInvalidPinSignature
	}
	if !ed25519.Verify(pub, CanonicalSigningPayload(pin), sig) {
		return ErrInvalidPinSignature
	}
	return nil
}

// FormatProvenanceLabel produces honest provenance copy for origin-pinned PC games.
// It NEVER claims "Verified safe".
func FormatProvenanceLabel(originID string, checkedAt time.Time) string {
	origin := strings.TrimSpace(originID)
	if len(origin) > 128 {
		origin = origin[:128]
	}
	if origin == "" {
		return ""
	}
	if !checkedAt.IsZero() {
		return fmt.Sprintf("Matches official post (%s, checked %s)", origin, checkedAt.UTC().Format("2006-01-02"))
	}
	return fmt.Sprintf("Matches official post (%s)", origin)
}

var (
	slugBracketRe  = regexp.MustCompile(`[\[\(\{][^\]\)\}]*[\]\)\}]`)
	slugVersionRe  = regexp.MustCompile(`(?i)\b(?:v\d+(?:\.\d+)*|build[\s._-]*\d+|repack|multi\d+|goty|deluxe|edition|pc)\b`)
	slugNonAlnumRe = regexp.MustCompile(`[^a-z0-9]+`)
)

// NormalizeReleaseSlug maps a release or post title to a deterministic slug
// used to match claimed origin releases against official posts.
func NormalizeReleaseSlug(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = slugBracketRe.ReplaceAllString(s, " ")
	s = strings.NewReplacer(".", " ", "_", " ", "-", " ").Replace(s)
	s = slugVersionRe.ReplaceAllString(s, " ")
	s = strings.ToLower(s)
	s = slugNonAlnumRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 120 {
		s = strings.TrimRight(s[:120], "-")
	}
	return s
}

// NewPinFromValidated builds an OriginPin directly from a validated official
// .torrent file fetched from a canonical origin.
func NewPinFromValidated(originID, canonicalURL, releaseSlug string, validated metainfo.ValidatedInfo, seenAt time.Time) (OriginPin, error) {
	treeDigest, err := ComputeCanonicalFileTreeDigest(validated)
	if err != nil {
		return OriginPin{}, err
	}
	if seenAt.IsZero() {
		seenAt = time.Now().UTC()
	}
	seenAt = seenAt.UTC().Truncate(time.Second)
	var v1, v2 []byte
	if validated.Identities.V1 != nil {
		v1 = append([]byte(nil), validated.Identities.V1.Bytes()...)
	}
	if validated.Identities.V2 != nil {
		v2 = append([]byte(nil), validated.Identities.V2.Bytes()...)
	}
	if len(v1) == 0 && len(v2) == 0 {
		return OriginPin{}, errors.New("originpins: validated torrent has no v1 or v2 info hash")
	}
	piecesDigest := ComputePiecesDigest(validated)
	v2Roots := ComputeV2FileRoots(validated)
	if len(v2) == 32 && len(v2Roots) == 0 {
		return OriginPin{}, ErrEmptyFileTree
	}
	contentDigest := ComputeContentMatchDigest(validated.Info.PieceLength, piecesDigest, v2Roots, treeDigest)
	slug := NormalizeReleaseSlug(releaseSlug)
	if slug == "" {
		slug = NormalizeReleaseSlug(validated.Info.BestName())
	}
	return OriginPin{
		OriginID:                strings.TrimSpace(originID),
		CanonicalURL:            strings.TrimSpace(canonicalURL),
		ReleaseSlug:             slug,
		InfoHashV1:              v1,
		InfoHashV2:              v2,
		PieceLength:             validated.Info.PieceLength,
		PiecesDigest:            piecesDigest,
		V2FileRoots:             v2Roots,
		CanonicalFileTreeDigest: treeDigest,
		ContentMatchDigest:      contentDigest,
		FirstSeenUTC:            seenAt,
		LastSeenUTC:             seenAt,
		Status:                  StatusActive,
		OriginEnabled:           true,
	}, nil
}
