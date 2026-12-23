package admission

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/banning"
)

var (
	stage0VideoExts = map[string]bool{
		"mkv": true, "mp4": true, "avi": true, "mov": true, "m4v": true,
		"wmv": true, "webm": true, "ts": true, "m2ts": true, "mpg": true,
		"mpeg": true, "vob": true, "flv": true, "ogm": true,
	}
	stage0AudioExts = map[string]bool{
		"mp3": true, "flac": true, "aac": true, "ogg": true, "opus": true,
		"m4a": true, "m4b": true, "wav": true, "alac": true, "wma": true,
	}
	stage0BookExts = map[string]bool{
		"epub": true, "pdf": true, "mobi": true, "azw3": true, "cbz": true, "cbr": true,
	}
)

// Stage0Result describes the deterministic pre-DB safety and media-family decision.
type Stage0Result struct {
	Allowed            bool
	Reason             negcache.Reason
	Detail             string
	PrivacyExcluded    bool // true for private/CSAM/banned: never emit to telemetry tap
	PrimaryExt         string
	TotalSize          int64
	FilesCount         int
	PaddingFilesCount  int
	PaddingBytes       int64
	FullFileListSHA256 string
}

// EvaluateStage0 performs deterministic, zero-I/O filtering before any external
// processor call or PostgreSQL access.
func EvaluateStage0(
	validated metainfo.ValidatedInfo,
	csam csamblocklist.Manager,
	banningChecker banning.Checker,
	namePolicy *namepolicy.Policy,
	allowedFamilies []string,
) Stage0Result {
	return EvaluateStage0WithCuration(validated, csam, banningChecker, namePolicy, allowedFamilies, nil)
}

// EvaluateStage0WithCuration performs Stage 0 checks plus optional pre-map
// curation rules (explicit adult/hentai patterns, foreign-dub groups, and
// non-Latin script filtering).
func EvaluateStage0WithCuration(
	validated metainfo.ValidatedInfo,
	csam csamblocklist.Manager,
	banningChecker banning.Checker,
	namePolicy *namepolicy.Policy,
	allowedFamilies []string,
	curationPolicy *curation.CompiledPolicy,
) Stage0Result {
	info := validated.Info
	if info.Private != nil && *info.Private {
		return Stage0Result{
			Allowed:         false,
			Reason:          negcache.ReasonPrivate,
			Detail:          "private_torrent",
			PrivacyExcluded: true,
		}
	}

	identity := validated.Identities.Canonical()
	if csam != nil {
		if csam.IsBlocked(identity) ||
			(validated.Identities.V1 != nil && csam.IsBlocked(*validated.Identities.V1)) ||
			(validated.Identities.V2 != nil && csam.IsBlocked(*validated.Identities.V2)) {
			return Stage0Result{
				Allowed:         false,
				Reason:          negcache.ReasonCSAM,
				Detail:          "csam_blocklist",
				PrivacyExcluded: true,
			}
		}
	}
	if banningChecker != nil {
		if err := banningChecker.Check(info); err != nil {
			return Stage0Result{
				Allowed:         false,
				Reason:          negcache.ReasonCSAM,
				Detail:          "banned_keyword",
				PrivacyExcluded: true,
			}
		}
	}

	bestName := info.BestName()
	if namePolicy != nil {
		d := namePolicy.Evaluate(identity, bestName)
		if !d.Eligible {
			namePolicy.Observe("admission_stage0", d)
			return Stage0Result{
				Allowed: false,
				Reason:  negcache.ReasonNamePolicy,
				Detail:  "name_policy_excluded",
			}
		}
	}

	// File inventory & payload safety checks mirroring processors.publicationPayloadReason.
	// Note: ParseDiscoveredInfo populates validated.Files via UpvertedV1Files(), which
	// emits a synthetic 1-element slice with Path == nil for v1 single-file torrents
	// (len(info.Files) == 0 && !info.HasV2()). Detect single-file layout explicitly so
	// v1 single-file releases validate against info.BestName() instead of an empty path.
	files := validated.Files
	if len(files) == 0 && !info.HasV2() {
		files = info.Files
	}
	isSingleFile := len(files) == 0 || (!info.HasV2() && len(info.Files) == 0)

	if len(allowedFamilies) == 0 {
		allowedFamilies = []string{"video"}
	}
	allowVideo := slices.Contains(allowedFamilies, "video")
	allowAudio := slices.Contains(allowedFamilies, "audio")
	allowBook := slices.Contains(allowedFamilies, "book")

	isAllowedMediaExt := func(ext string) bool {
		if allowVideo && stage0VideoExts[ext] {
			return true
		}
		if allowAudio && stage0AudioExts[ext] {
			return true
		}
		if allowBook && stage0BookExts[ext] {
			return true
		}
		return false
	}

	var (
		totalSize         int64
		mediaBytes        int64
		primaryExt        string
		primaryBytes      int64
		filesCount        int
		paddingFilesCount int
		paddingBytes      int64
		realFilePaths     []string
	)
	listHasher := sha256.New()
	hashFileEntry := func(kind string, idx int, path string, rawPath string, size int64, attr string, isPadding bool) {
		// Length-prefix all string fields so crafted paths or attr strings can never collide record boundaries.
		_, _ = fmt.Fprintf(
			listHasher,
			"%s:%d:%d:%s:%d:%s:%d:%d:%s:%t\n",
			kind, idx, len(path), path, len(rawPath), rawPath, size, len(attr), attr, isPadding,
		)
	}

	hasUnsafeAttr := func(attr string, hasSymlink bool) bool {
		if hasSymlink || strings.ContainsAny(attr, "xlXL") {
			return true
		}
		for _, r := range attr {
			if unicode.IsControl(r) {
				return true
			}
		}
		return false
	}

	validateEntrySafety := func(path string, size int64, attr string, hasSymlink bool) (string, negcache.Reason, string) {
		if size < 0 {
			return "", negcache.ReasonUnsafePayload, "negative_file_size"
		}
		if hasUnsafeAttr(attr, hasSymlink) {
			return "", negcache.ReasonUnsafePayload, "unsafe_file_attributes"
		}
		_, ext, safe := processors.ValidateMediaPath(path)
		if !safe {
			return "", negcache.ReasonUnsafePayload, "unsafe_media_path"
		}
		if processors.IsDangerousMediaExt(ext) {
			return ext, negcache.ReasonUnsafePayload, "unsafe_media_payload"
		}
		return ext, negcache.ReasonNone, ""
	}

	checkMediaOrSidecar := func(ext string, size int64) (negcache.Reason, string) {
		if size > primaryBytes {
			primaryBytes = size
			primaryExt = ext
		}
		if isAllowedMediaExt(ext) {
			mediaBytes += size
			return negcache.ReasonNone, ""
		}
		if !processors.IsAllowedMediaSidecarExt(ext) {
			return negcache.ReasonNoAllowedMedia, "unsupported_media_sidecar"
		}
		return negcache.ReasonNone, ""
	}

	// Enforce the same extension allowlist on raw Path/Name when a UTF-8 alias differs,
	// so dual-path/dual-name entries cannot downgrade Stage 0 from allowlist to blocklist.
	validateRawAliasAllowlist := func(rawPath string, bestExt string, size int64, attr string, hasSymlink bool, requireMedia bool) (negcache.Reason, string) {
		rawExt, reason, detail := validateEntrySafety(rawPath, size, attr, hasSymlink)
		if reason != negcache.ReasonNone {
			return reason, detail
		}
		if requireMedia {
			if !isAllowedMediaExt(rawExt) {
				if !processors.IsAllowedMediaSidecarExt(rawExt) {
					return negcache.ReasonNoAllowedMedia, "unsupported_media_sidecar"
				}
				return negcache.ReasonNoAllowedMedia, "missing_allowed_media_payload"
			}
			return negcache.ReasonNone, ""
		}
		if isAllowedMediaExt(bestExt) {
			if !isAllowedMediaExt(rawExt) {
				if !processors.IsAllowedMediaSidecarExt(rawExt) {
					return negcache.ReasonNoAllowedMedia, "unsupported_media_sidecar"
				}
				return negcache.ReasonNoAllowedMedia, "missing_allowed_media_payload"
			}
			return negcache.ReasonNone, ""
		}
		if !isAllowedMediaExt(rawExt) && !processors.IsAllowedMediaSidecarExt(rawExt) {
			return negcache.ReasonNoAllowedMedia, "unsupported_media_sidecar"
		}
		return negcache.ReasonNone, ""
	}

	failResult := func(reason negcache.Reason, detail string) Stage0Result {
		return Stage0Result{
			Allowed:           false,
			Reason:            reason,
			Detail:            detail,
			PrimaryExt:        primaryExt,
			TotalSize:         totalSize,
			FilesCount:        filesCount,
			PaddingFilesCount: paddingFilesCount,
			PaddingBytes:      paddingBytes,
		}
	}

	// Always validate root-level attributes and padding flags across ALL layouts
	// (single-file v1, multi-file v1, hybrid single/multi-file, and pure v2).
	if validated.HasUnsafeFileAttributes() || hasUnsafeAttr(info.Attr, len(info.SymlinkPath) > 0) {
		return failResult(negcache.ReasonUnsafePayload, "unsafe_file_attributes")
	}
	if strings.ContainsAny(info.Attr, "pP") {
		return failResult(negcache.ReasonUnsafePayload, "invalid_padding_file")
	}

	if isSingleFile {
		// Single-file v1 torrent.
		if info.Length <= 0 {
			return failResult(negcache.ReasonNoAllowedMedia, "zero_size")
		}
		totalSize = info.Length
		filesCount = 1
		ext, reason, detail := validateEntrySafety(bestName, info.Length, info.Attr, len(info.SymlinkPath) > 0)
		if reason != negcache.ReasonNone {
			return failResult(reason, detail)
		}
		rawAlias := ""
		if info.NameUtf8 != "" && info.Name != "" && info.Name != info.NameUtf8 {
			rawAlias = info.Name
			if r, d := validateRawAliasAllowlist(info.Name, ext, info.Length, info.Attr, len(info.SymlinkPath) > 0, true); r != negcache.ReasonNone {
				return failResult(r, d)
			}
		}
		hashFileEntry("single", 0, bestName, rawAlias, info.Length, info.Attr, false)
		if reason, detail := checkMediaOrSidecar(ext, info.Length); reason != negcache.ReasonNone {
			return failResult(reason, detail)
		}
	} else {
		realFilePaths = make([]string, 0, len(files))
		var v1Offset int64
		for idx, f := range files {
			parts := f.BestPath()
			p := strings.Join(parts, "/")
			hasSymlink := len(f.SymlinkPath) > 0

			// Always validate every file entry (size, attributes, path, dangerous
			// extensions — including raw Path when PathUtf8 differs) BEFORE any
			// padding check so malicious entries disguised as padding never bypass Stage 0.
			ext, reason, detail := validateEntrySafety(p, f.Length, f.Attr, hasSymlink)
			if reason != negcache.ReasonNone {
				return failResult(reason, detail)
			}
			hasDistinctRaw := len(f.Path) > 0 && len(f.PathUtf8) > 0 && !slices.Equal(f.Path, f.PathUtf8)
			rawJoined := ""
			if hasDistinctRaw {
				rawJoined = strings.Join(f.Path, "/")
				if _, rawReason, rawDetail := validateEntrySafety(rawJoined, f.Length, f.Attr, hasSymlink); rawReason != negcache.ReasonNone {
					return failResult(rawReason, rawDetail)
				}
			}

			claimsPadding := model.HasPaddingMarker(f.Attr, parts) ||
				(len(f.Path) > 0 && model.HasPaddingMarker(f.Attr, f.Path))
			if claimsPadding {
				validPad := !info.HasV2() &&
					model.IsValidPaddingFile(f.Attr, parts, f.Length, v1Offset, info.PieceLength, hasSymlink) &&
					(len(f.Path) == 0 || model.IsValidPaddingPath(f.Attr, f.Path))
				if !validPad {
					return failResult(negcache.ReasonUnsafePayload, "invalid_padding_file")
				}
				paddingFilesCount++
				paddingBytes += f.Length
				hashFileEntry("file", idx, p, rawJoined, f.Length, f.Attr, true)
				if v1Offset > math.MaxInt64-f.Length {
					return failResult(negcache.ReasonUnsafePayload, "file_size_overflow")
				}
				v1Offset += f.Length
				continue
			}

			if hasDistinctRaw {
				if rawReason, rawDetail := validateRawAliasAllowlist(rawJoined, ext, f.Length, f.Attr, hasSymlink, false); rawReason != negcache.ReasonNone {
					return failResult(rawReason, rawDetail)
				}
			}

			hashFileEntry("file", idx, p, rawJoined, f.Length, f.Attr, false)
			if !info.HasV2() && f.Length > 0 {
				if v1Offset > math.MaxInt64-f.Length {
					return failResult(negcache.ReasonUnsafePayload, "file_size_overflow")
				}
				v1Offset += f.Length
			}
			filesCount++
			if totalSize > math.MaxInt64-f.Length {
				return failResult(negcache.ReasonUnsafePayload, "file_size_overflow")
			}
			totalSize += f.Length
			if reason, detail := checkMediaOrSidecar(ext, f.Length); reason != negcache.ReasonNone {
				return failResult(reason, detail)
			}
			if p != "" {
				realFilePaths = append(realFilePaths, p)
			}
		}

		// Hybrid torrents carry an additional v1 layout (single-file or multi-file)
		// that v1-only peers read directly. Validate every v1 entry (including root
		// single-file raw info.Name and v1 padding files) against the same safety
		// and allowlist rules.
		if validated.Identities.V1 != nil && validated.Identities.V2 != nil {
			var hybridOffset int64
			v1Idx := 0
			for vf := range info.UpvertedV1Files() {
				vParts := vf.BestPath()
				rawParts := vf.Path
				vAttr := vf.Attr
				vHasSymlink := len(vf.SymlinkPath) > 0
				isSingleHybridV1 := len(info.Files) == 0
				if isSingleHybridV1 {
					vParts = []string{bestName}
					if info.Name != "" {
						rawParts = []string{info.Name}
					}
					vAttr = info.Attr
					vHasSymlink = len(info.SymlinkPath) > 0
				}
				vp := strings.Join(vParts, "/")
				vExt, reason, detail := validateEntrySafety(vp, vf.Length, vAttr, vHasSymlink)
				if reason != negcache.ReasonNone {
					return failResult(reason, detail)
				}
				vHasDistinctRaw := len(rawParts) > 0 && !slices.Equal(rawParts, vParts)
				vRawJoined := ""
				if vHasDistinctRaw {
					vRawJoined = strings.Join(rawParts, "/")
					if _, rawReason, rawDetail := validateEntrySafety(vRawJoined, vf.Length, vAttr, vHasSymlink); rawReason != negcache.ReasonNone {
						return failResult(rawReason, rawDetail)
					}
				}
				claimsPadding := model.HasPaddingMarker(vAttr, vParts) ||
					(len(rawParts) > 0 && model.HasPaddingMarker(vAttr, rawParts))
				if claimsPadding {
					validPad := !isSingleHybridV1 &&
						strings.Contains(vAttr, "p") &&
						model.IsValidPaddingFile(vAttr, vParts, vf.Length, hybridOffset, info.PieceLength, vHasSymlink) &&
						(len(rawParts) == 0 || model.IsValidPaddingPath(vAttr, rawParts))
					if !validPad {
						return failResult(negcache.ReasonUnsafePayload, "invalid_padding_file")
					}
					paddingFilesCount++
					paddingBytes += vf.Length
					hashFileEntry("v1", v1Idx, vp, vRawJoined, vf.Length, vAttr, true)
				} else {
					if vHasDistinctRaw {
						if rawReason, rawDetail := validateRawAliasAllowlist(vRawJoined, vExt, vf.Length, vAttr, vHasSymlink, isSingleHybridV1); rawReason != negcache.ReasonNone {
							return failResult(rawReason, rawDetail)
						}
					}
					hashFileEntry("v1", v1Idx, vp, vRawJoined, vf.Length, vAttr, false)
				}
				if vf.Length > 0 {
					if hybridOffset > math.MaxInt64-vf.Length {
						return failResult(negcache.ReasonUnsafePayload, "file_size_overflow")
					}
					hybridOffset += vf.Length
				}
				v1Idx++
			}
		}
	}

	fullDigest := hex.EncodeToString(listHasher.Sum(nil))

	if totalSize <= 0 || mediaBytes <= totalSize/2 {
		return Stage0Result{
			Allowed:            false,
			Reason:             negcache.ReasonNoAllowedMedia,
			Detail:             "missing_allowed_media_payload",
			PrimaryExt:         primaryExt,
			TotalSize:          totalSize,
			FilesCount:         filesCount,
			PaddingFilesCount:  paddingFilesCount,
			PaddingBytes:       paddingBytes,
			FullFileListSHA256: fullDigest,
		}
	}

	if curationPolicy != nil {
		if dec := curationPolicy.EvaluatePreMap(bestName, realFilePaths); !dec.Allowed {
			return Stage0Result{
				Allowed:            false,
				Reason:             dec.NegCache,
				Detail:             "curation_" + dec.Reason,
				PrimaryExt:         primaryExt,
				TotalSize:          totalSize,
				FilesCount:         filesCount,
				PaddingFilesCount:  paddingFilesCount,
				PaddingBytes:       paddingBytes,
				FullFileListSHA256: fullDigest,
			}
		}
	}

	return Stage0Result{
		Allowed:            true,
		Reason:             negcache.ReasonNone,
		Detail:             "stage0_pass",
		PrimaryExt:         primaryExt,
		TotalSize:          totalSize,
		FilesCount:         filesCount,
		PaddingFilesCount:  paddingFilesCount,
		PaddingBytes:       paddingBytes,
		FullFileListSHA256: fullDigest,
	}
}

func isZeroHash(h protocol.InfoHash) bool {
	return len(h.Bytes()) == 0
}
