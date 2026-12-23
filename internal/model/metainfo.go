package model

import (
	"errors"
	"math"
	"strings"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
)

func (t Torrent) LegacyInfoHash() (protocol.ID, error) {
	if t.InfoHash.IsV2() {
		return protocol.ID{}, errors.New("v2 identity requires the v2 API")
	}
	return t.InfoHash.WireID(), nil
}

func (t TorrentFile) LegacyInfoHash() (protocol.ID, error) {
	if t.InfoHash.IsV2() {
		return protocol.ID{}, errors.New("v2 identity requires the v2 API")
	}
	return t.InfoHash.WireID(), nil
}

func hasUnsafeAttr(attr string) bool {
	if strings.ContainsAny(attr, "xlXL") {
		return true
	}
	for _, r := range attr {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// HasPaddingMarker reports whether a file entry claims to be a BEP 47 or
// BitComet padding entry via its attr flag or path components. Case-insensitive
// matching ensures variants like ".PAD" or attr="P" are caught and validated
// strictly instead of bypassing padding checks.
func HasPaddingMarker(attr string, pathParts []string) bool {
	if strings.ContainsAny(attr, "pP") {
		return true
	}
	for _, p := range pathParts {
		if strings.EqualFold(p, ".pad") || strings.HasPrefix(strings.ToLower(p), "_____padding_file_") {
			return true
		}
	}
	return false
}

func isBenignCustomPaddingStem(stem string) bool {
	if stem == "" {
		return false
	}
	allDigits := true
	for i := 0; i < len(stem); i++ {
		if stem[i] < '0' || stem[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return true
	}
	var rest string
	switch {
	case strings.HasPrefix(stem, "padding"):
		rest = stem[len("padding"):]
	case strings.HasPrefix(stem, "pad"):
		rest = stem[len("pad"):]
	default:
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if !((c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// IsValidPaddingPath verifies that pathParts represents a safe, strictly benign
// padding file name rather than an executable, script, arbitrary payload, or
// traversal path disguised under a padding marker.
func IsValidPaddingPath(attr string, pathParts []string) bool {
	if len(pathParts) == 0 || hasUnsafeAttr(attr) {
		return false
	}
	padIdx := -1
	bitCometIdx := -1
	for i, part := range pathParts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "/\\:") {
			return false
		}
		for _, r := range part {
			if unicode.IsControl(r) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
				return false
			}
		}
		if strings.EqualFold(part, ".pad") {
			// Require exact lowercase ".pad" segment, at most once.
			if part != ".pad" || padIdx >= 0 {
				return false
			}
			padIdx = i
		}
		if strings.HasPrefix(strings.ToLower(part), "_____padding_file_") {
			if !strings.HasPrefix(part, "_____padding_file_") || bitCometIdx >= 0 {
				return false
			}
			bitCometIdx = i
		}
	}

	base := pathParts[len(pathParts)-1]
	lowerBase := strings.ToLower(strings.TrimRight(strings.TrimSpace(base), ". "))
	if lowerBase == "" {
		return false
	}

	// Case 1: BEP 47 ".pad/<digits>" (must be immediate parent of a strictly numeric filename).
	if padIdx >= 0 {
		if padIdx != len(pathParts)-2 || len(base) == 0 {
			return false
		}
		for i := 0; i < len(base); i++ {
			if base[i] < '0' || base[i] > '9' {
				return false
			}
		}
		return true
	}

	dot := strings.LastIndexByte(lowerBase, '.')

	// Case 2: BitComet "_____padding_file_*" (must be final path segment, never a directory
	// hiding a child payload, and must not carry a file extension).
	if bitCometIdx >= 0 {
		if bitCometIdx != len(pathParts)-1 {
			return false
		}
		if dot < 0 {
			return true
		}
		// Genuine BitComet placeholders include "0.85..." followed by trailing underscores
		// (e.g. "...0.85或以上版本____"), never an executable/script/archive extension.
		return strings.HasSuffix(lowerBase, "____")
	}

	// Case 3: Explicit BEP 47 attr="p" (lowercase only) with an explicitly padding-named
	// stem ("pad*", "padding*", or digits) and optional ".pad" or ".bin" suffix.
	if !strings.Contains(attr, "p") {
		return false
	}
	if dot < 0 {
		return isBenignCustomPaddingStem(lowerBase)
	}
	stem := lowerBase[:dot]
	ext := lowerBase[dot+1:]
	if ext != "pad" && ext != "bin" {
		return false
	}
	return isBenignCustomPaddingStem(stem)
}

// IsPaddingAligned reports whether a padding file of length bytes at byte
// offset strictly aligns the v1 torrent stream to pieceLength.
func IsPaddingAligned(length, offset, pieceLength int64) bool {
	if pieceLength <= 0 || offset <= 0 || length <= 0 || length >= pieceLength {
		return false
	}
	rem := offset % pieceLength
	return rem != 0 && length == pieceLength-rem
}

// IsValidPaddingFile verifies that a v1 metainfo file entry is a genuine,
// benign, piece-boundary-aligned BEP 47 or BitComet padding entry. Entries with
// execute/symlink attributes, dangerous or unexpected names/extensions, or
// unaligned sizes are never treated as padding.
func IsValidPaddingFile(attr string, pathParts []string, length, offset, pieceLength int64, hasSymlink bool) bool {
	if hasSymlink || hasUnsafeAttr(attr) {
		return false
	}
	if !HasPaddingMarker(attr, pathParts) {
		return false
	}
	if !IsValidPaddingPath(attr, pathParts) {
		return false
	}
	return IsPaddingAligned(length, offset, pieceLength)
}

// IsPaddingFile identifies benign BEP 47 v1 padding files (attr containing 'p',
// a ".pad" directory segment, or BitComet padding placeholders) while refusing
// unsafe attributes or disguised non-padding file names. Callers with access to
// file lengths and piece length should prefer IsValidPaddingFile.
func IsPaddingFile(attr string, pathParts []string) bool {
	if hasUnsafeAttr(attr) {
		return false
	}
	return HasPaddingMarker(attr, pathParts) && IsValidPaddingPath(attr, pathParts)
}

// TorrentFromMetadata projects already validated metadata into the catalogue.
// Hashes always come from the validation result, never a discovery prefix or
// caller-supplied name. Only verified, piece-aligned v1 padding files are
// excluded from listings while preserving each real file's original metainfo index.
func TorrentFromMetadata(metadata metainfo.ValidatedInfo, source string, savePieces bool, fileLimit uint) Torrent {
	info := metadata.Info
	hash := metadata.Identities.Canonical()
	type indexedFile struct {
		idx  int
		path string
		size uint
	}
	realFiles := make([]indexedFile, 0, len(metadata.Files))
	var realTotal uint
	var v1Offset int64
	v1OffsetOverflow := false
	dualPathExtMismatch := false
	seenPaths := make(map[string]struct{}, len(metadata.Files))
	for idx, f := range metadata.Files {
		parts := f.BestPath()
		hasSymlink := len(f.SymlinkPath) > 0
		isPad := !info.HasV2() &&
			!v1OffsetOverflow &&
			IsValidPaddingFile(f.Attr, parts, f.Length, v1Offset, info.PieceLength, hasSymlink) &&
			(len(f.Path) == 0 || IsValidPaddingPath(f.Attr, f.Path))
		if !info.HasV2() && f.Length > 0 {
			if v1Offset > math.MaxInt64-f.Length {
				v1OffsetOverflow = true
			} else {
				v1Offset += f.Length
			}
		}
		if isPad {
			continue
		}
		if len(f.Path) > 0 && len(f.PathUtf8) > 0 && normalizedPathExt(f.Path) != normalizedPathExt(f.PathUtf8) {
			dualPathExtMismatch = true
		}
		path := strings.Join(parts, "/")
		// Legacy storage keys files by (info_hash, path) with first-writer-wins;
		// drop later duplicates here so FilesCount and Size match what is stored.
		if _, dup := seenPaths[path]; dup {
			continue
		}
		seenPaths[path] = struct{}{}
		var sz uint
		if f.Length > 0 {
			sz = uint(f.Length)
			realTotal += sz
		}
		realFiles = append(realFiles, indexedFile{
			idx:  idx,
			path: path,
			size: sz,
		})
	}

	t := Torrent{
		InfoHash:    hash,
		InfoHashV2:  metadata.Identities.V2,
		Name:        info.BestName(),
		Size:        realTotal,
		FilesStatus: FilesStatusMulti,
		FilesCount:  NewNullUint(uint(len(realFiles))),
	}
	if info.Private != nil {
		t.Private = *info.Private
	}
	if metadata.HasUnsafeFileAttributes() || dualPathExtMismatch || hasDualPathExtensionMismatch(metadata) {
		t.Tags = []TorrentTag{{InfoHash: hash, Name: UnsafeFileAttributesTag}}
	}
	// In v2 the advisory name does not determine the actual single-file path.
	// Preserve a different file-tree path by using the ordinary file listing.
	if len(realFiles) == 1 && (info.MetaVersion == 0 && len(info.Files) == 0 ||
		info.MetaVersion == 2 && len(metadata.Files) == 1 && len(metadata.Files[0].Path) == 1 && metadata.Files[0].Path[0] == info.BestName()) {
		t.FilesStatus = FilesStatusSingle
		t.FilesCount = NullUint{}
		t.Size = uint(info.TotalLength())
	} else {
		for _, rf := range realFiles {
			if uint(len(t.Files)) >= fileLimit {
				t.FilesStatus = FilesStatusOverThreshold
				break
			}
			t.Files = append(t.Files, TorrentFile{InfoHash: hash, Index: uint(rf.idx), Path: rf.path, Size: rf.size})
		}
	}
	if savePieces && len(info.Pieces) > 0 {
		t.Pieces = TorrentPieces{InfoHash: hash, PieceLength: info.PieceLength, Pieces: info.Pieces}
	}
	t.Sources = []TorrentsTorrentSource{{InfoHash: hash, Source: source}}
	return t
}

func normalizedPathExt(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	base := strings.ToLower(strings.TrimRight(strings.TrimSpace(parts[len(parts)-1]), ". "))
	if dot := strings.LastIndexByte(base, '.'); dot >= 0 && dot+1 < len(base) {
		return base[dot+1:]
	}
	return ""
}

// hasDualPathExtensionMismatch reports whether a v1 single-file or hybrid v1
// entry supplies conflicting file extensions between raw "name"/"path" and
// "name.utf-8"/"path.utf-8" on a non-padding entry. Flagging this with
// UnsafeFileAttributesTag ensures non-Stage-0 publication paths reject
// extension-spoofed dual-path entries without false-tagging pure v2 advisory
// names or localized BitComet padding names.
func hasDualPathExtensionMismatch(metadata metainfo.ValidatedInfo) bool {
	info := metadata.Info
	// Root info.Name is an actual filename only on v1 single-file and hybrid single-file torrents.
	if metadata.Identities.V1 != nil && len(info.Files) == 0 && info.Name != "" && info.NameUtf8 != "" {
		if normalizedPathExt([]string{info.Name}) != normalizedPathExt([]string{info.NameUtf8}) {
			return true
		}
	}
	if metadata.Identities.V1 != nil && metadata.Identities.V2 != nil {
		var offset int64
		offsetOverflow := false
		for vf := range info.UpvertedV1Files() {
			parts := vf.BestPath()
			isPad := !offsetOverflow &&
				strings.Contains(vf.Attr, "p") &&
				IsValidPaddingFile(vf.Attr, parts, vf.Length, offset, info.PieceLength, len(vf.SymlinkPath) > 0) &&
				(len(vf.Path) == 0 || IsValidPaddingPath(vf.Attr, vf.Path))
			if vf.Length > 0 {
				if offset > math.MaxInt64-vf.Length {
					offsetOverflow = true
				} else {
					offset += vf.Length
				}
			}
			if isPad {
				continue
			}
			if len(vf.Path) > 0 && len(vf.PathUtf8) > 0 {
				if normalizedPathExt(vf.Path) != normalizedPathExt(vf.PathUtf8) {
					return true
				}
			}
		}
	}
	return false
}
