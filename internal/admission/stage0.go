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
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/banning"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
)

const minTSVideoBytes int64 = 2 * 1024 * 1024

var stage0VideoExts = map[string]bool{
	"mkv": true, "mp4": true, "avi": true, "mov": true, "m4v": true,
	"wmv": true, "webm": true, "ts": true, "m2ts": true, "mpg": true,
	"mpeg": true, "vob": true, "flv": true, "ogm": true,
}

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
	MatchedFamilies    []string
	FullFileSummary    v1.FullFileSummary
}

type familyTracker struct {
	name               string
	enabled            bool
	ok                 bool
	payloadBytes       int64
	sawDangerous       bool
	sawUnsupportedSide bool
	sawMissingMedia    bool
	forbidDangerous    bool
	isPrimary          func(string) bool
	isSidecar          func(string) bool
	isExtra            func(path string) bool // passive extras judged by full path; nil for families without any
}

func (ft *familyTracker) checkEntry(path, rawPath, ext, rawExt string, hasDistinctRaw bool, size int64, countBytes, requirePrimary bool) {
	if !ft.enabled || !ft.ok {
		return
	}
	if processors.IsHardDropperExt(ext) || (hasDistinctRaw && processors.IsHardDropperExt(rawExt)) {
		ft.ok = false
		ft.sawDangerous = true
		return
	}
	if ft.forbidDangerous && (processors.IsDangerousMediaExt(ext) || (hasDistinctRaw && processors.IsDangerousMediaExt(rawExt))) {
		ft.ok = false
		ft.sawDangerous = true
		return
	}
	if !ft.forbidDangerous {
		// Opt-in game_pc profile: hard droppers, unsafe paths, and unsafe attrs
		// are checked unconditionally; count recognized PC game payload bytes.
		if countBytes && processors.IsGamePCPayloadExt(ext) {
			ft.payloadBytes += size
		}
		return
	}

	bestPrimary := ft.isPrimary(ext)
	bestSidecar := ft.isSidecar(ext)
	// Extras never stand in for the media file itself.
	allowsExtra := ft.isExtra != nil && !requirePrimary
	bestExtra := allowsExtra && !bestPrimary && !bestSidecar && ft.isExtra(path)
	if !bestPrimary && !bestSidecar && !bestExtra {
		ft.ok = false
		ft.sawUnsupportedSide = true
		return
	}
	if requirePrimary && !bestPrimary {
		ft.ok = false
		ft.sawMissingMedia = true
		return
	}
	if hasDistinctRaw {
		rawPrimary := ft.isPrimary(rawExt)
		rawSidecar := ft.isSidecar(rawExt)
		rawExtra := allowsExtra && !rawPrimary && !rawSidecar && ft.isExtra(rawPath)
		// Both names of an extra must describe the same kind of file.
		if (!rawPrimary && !rawSidecar && !rawExtra) ||
			((bestExtra || rawExtra) && (bestExtra != rawExtra || ext != rawExt)) {
			ft.ok = false
			ft.sawUnsupportedSide = true
			return
		}
		if (requirePrimary || bestPrimary) && !rawPrimary {
			ft.ok = false
			ft.sawMissingMedia = true
			return
		}
	}
	if countBytes && bestPrimary {
		ft.payloadBytes += size
	}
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
// non-Latin script filtering). Each enabled media family is evaluated
// independently across 100% of metainfo entries so enabling one family never
// weakens another family's safety or extension allowlist.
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
	expanded := csamblocklist.ExpandIdentities(validated.Identities, identity)
	if csam != nil {
		for _, candidate := range expanded {
			if csam.IsBlocked(candidate) {
				return Stage0Result{
					Allowed:         false,
					Reason:          negcache.ReasonCSAM,
					Detail:          "csam_blocklist",
					PrivacyExcluded: true,
				}
			}
		}
	}
	if csamblocklist.MatchesBannedKeyword(model.TorrentFromMetadata(validated, "dht", false, metainfo.MaxFilesCount)) {
		return Stage0Result{
			Allowed:         false,
			Reason:          negcache.ReasonCSAM,
			Detail:          "banned_keyword",
			PrivacyExcluded: true,
		}
	}
	if banningChecker != nil {
		if err := banningChecker.Check(info); err != nil {
			return Stage0Result{
				Allowed:         false,
				Reason:          negcache.ReasonScopeExcluded,
				Detail:          "ban_check_failed",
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
		allowedFamilies = []string{processors.FamilyVideo}
	}
	hasFamily := func(name string) bool {
		for _, f := range allowedFamilies {
			if strings.EqualFold(strings.TrimSpace(f), name) {
				return true
			}
		}
		return false
	}

	videoFam := &familyTracker{
		name:            processors.FamilyVideo,
		enabled:         hasFamily(processors.FamilyVideo),
		ok:              true,
		forbidDangerous: true,
		isPrimary:       processors.IsVideoMediaExt,
		isSidecar:       processors.IsAllowedMediaSidecarExt,
		isExtra:         processors.IsVideoExtraFile,
	}
	audioFam := &familyTracker{
		name:            processors.FamilyAudio,
		enabled:         hasFamily(processors.FamilyAudio),
		ok:              true,
		forbidDangerous: true,
		isPrimary:       processors.IsAudioMediaExt,
		isSidecar:       processors.IsAllowedMediaSidecarExt,
	}
	bookFam := &familyTracker{
		name:            processors.FamilyBook,
		enabled:         hasFamily(processors.FamilyBook),
		ok:              true,
		forbidDangerous: true,
		isPrimary:       processors.IsBookPayloadExt,
		isSidecar:       processors.IsBookSidecarExt,
	}
	romFam := &familyTracker{
		name:            processors.FamilyGameROM,
		enabled:         hasFamily(processors.FamilyGameROM),
		ok:              true,
		forbidDangerous: true,
		isPrimary:       processors.IsGameROMExt,
		isSidecar:       processors.IsAllowedMediaSidecarExt,
	}
	pcFam := &familyTracker{
		name:            processors.FamilyGamePC,
		enabled:         hasFamily(processors.FamilyGamePC),
		ok:              true,
		forbidDangerous: false,
	}
	allFamilies := []*familyTracker{videoFam, audioFam, bookFam, romFam, pcFam}

	var (
		totalSize         int64
		primaryExt        string
		primaryBytes      int64
		filesCount        int
		paddingFilesCount int
		paddingBytes      int64
		hardDropperCount  int64
		carrierCount      int64
		maxVideoBytes     int64
		totalVideoBytes   int64
		v1HardDroppers    int64
		v1Carriers        int64
		v1TotalSize       int64
		v1TotalVideoBytes int64
		v1MaxVideoBytes   int64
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

	// Universal path/size/attr validation that applies to EVERY entry before any
	// padding or family check.
	validateUniversalEntry := func(path string, size int64, attr string, hasSymlink bool) (string, negcache.Reason, string) {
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
		return ext, negcache.ReasonNone, ""
	}

	isCountedVideo := func(ext string, size int64) bool {
		return processors.IsVideoMediaExt(ext) && !(ext == "ts" && size < minTSVideoBytes)
	}

	recordNonPaddingEntry := func(path, rawPath, ext, rawExt string, hasDistinctRaw bool, size int64, countBytes, requirePrimary bool) {
		hasDropper := processors.IsHardDropperExt(ext) || (hasDistinctRaw && processors.IsHardDropperExt(rawExt))
		hasCarrier := processors.IsHostCarrierExt(ext) || (hasDistinctRaw && processors.IsHostCarrierExt(rawExt))
		hasVideo := isCountedVideo(ext, size) || (hasDistinctRaw && isCountedVideo(rawExt, size))
		if countBytes {
			if size > primaryBytes {
				primaryBytes = size
				primaryExt = ext
			}
			if hasDropper {
				hardDropperCount++
			}
			if hasCarrier {
				carrierCount++
			}
			if hasVideo {
				totalVideoBytes += size
				if size > maxVideoBytes {
					maxVideoBytes = size
				}
			}
		} else {
			// Hybrid v1 validation pass: track parallel v1 safety/video counters
			// so a malicious v1 layout can never hide executables or dominant
			// video payloads behind a clean v2 file tree.
			v1TotalSize += size
			if hasDropper {
				v1HardDroppers++
			}
			if hasCarrier {
				v1Carriers++
			}
			if hasVideo {
				v1TotalVideoBytes += size
				if size > v1MaxVideoBytes {
					v1MaxVideoBytes = size
				}
			}
		}
		for _, fam := range allFamilies {
			fam.checkEntry(path, rawPath, ext, rawExt, hasDistinctRaw, size, countBytes, requirePrimary)
		}
	}

	buildSummary := func(digest string) v1.FullFileSummary {
		return v1.FullFileSummary{
			TotalFiles:         int64(filesCount),
			PaddingFilesCount:  int64(paddingFilesCount),
			PaddingBytes:       paddingBytes,
			HardDropperCount:   max(hardDropperCount, v1HardDroppers),
			CarrierCount:       max(carrierCount, v1Carriers),
			MaxVideoBytes:      max(maxVideoBytes, v1MaxVideoBytes),
			FullFileListSHA256: digest,
			ScannerVersion:     processors.Stage0ScannerVersion,
		}
	}

	failResult := func(reason negcache.Reason, detail, digest string) Stage0Result {
		return Stage0Result{
			Allowed:            false,
			Reason:             reason,
			Detail:             detail,
			PrimaryExt:         primaryExt,
			TotalSize:          totalSize,
			FilesCount:         filesCount,
			PaddingFilesCount:  paddingFilesCount,
			PaddingBytes:       paddingBytes,
			FullFileListSHA256: digest,
			FullFileSummary:    buildSummary(digest),
		}
	}

	// Always validate root-level attributes and padding flags across ALL layouts
	// (single-file v1, multi-file v1, hybrid single/multi-file, and pure v2).
	if validated.HasUnsafeFileAttributes() || hasUnsafeAttr(info.Attr, len(info.SymlinkPath) > 0) {
		return failResult(negcache.ReasonUnsafePayload, "unsafe_file_attributes", "")
	}
	if strings.ContainsAny(info.Attr, "pP") {
		return failResult(negcache.ReasonUnsafePayload, "invalid_padding_file", "")
	}

	if isSingleFile {
		// Single-file v1 torrent.
		if info.Length <= 0 {
			return failResult(negcache.ReasonNoAllowedMedia, "zero_size", "")
		}
		totalSize = info.Length
		filesCount = 1
		ext, reason, detail := validateUniversalEntry(bestName, info.Length, info.Attr, len(info.SymlinkPath) > 0)
		if reason != negcache.ReasonNone {
			return failResult(reason, detail, "")
		}
		rawAlias := ""
		rawExt := ""
		hasDistinctRaw := info.NameUtf8 != "" && info.Name != "" && info.Name != info.NameUtf8
		if hasDistinctRaw {
			rawAlias = info.Name
			var r negcache.Reason
			var d string
			rawExt, r, d = validateUniversalEntry(info.Name, info.Length, info.Attr, len(info.SymlinkPath) > 0)
			if r != negcache.ReasonNone {
				return failResult(r, d, "")
			}
		}
		hashFileEntry("single", 0, bestName, rawAlias, info.Length, info.Attr, false)
		recordNonPaddingEntry(bestName, rawAlias, ext, rawExt, hasDistinctRaw, info.Length, true, true)
	} else {
		realFilePaths = make([]string, 0, len(files))
		var v1Offset int64
		for idx, f := range files {
			parts := f.BestPath()
			p := strings.Join(parts, "/")
			hasSymlink := len(f.SymlinkPath) > 0

			// Always validate every file entry (size, attributes, path — including
			// raw Path when PathUtf8 differs) BEFORE any padding check so malicious
			// entries disguised as padding never bypass Stage 0.
			ext, reason, detail := validateUniversalEntry(p, f.Length, f.Attr, hasSymlink)
			if reason != negcache.ReasonNone {
				return failResult(reason, detail, "")
			}
			hasDistinctRaw := len(f.Path) > 0 && len(f.PathUtf8) > 0 && !slices.Equal(f.Path, f.PathUtf8)
			rawJoined := ""
			rawExt := ""
			if hasDistinctRaw {
				rawJoined = strings.Join(f.Path, "/")
				var rawReason negcache.Reason
				var rawDetail string
				rawExt, rawReason, rawDetail = validateUniversalEntry(rawJoined, f.Length, f.Attr, hasSymlink)
				if rawReason != negcache.ReasonNone {
					return failResult(rawReason, rawDetail, "")
				}
			}

			claimsPadding := model.HasPaddingMarker(f.Attr, parts) ||
				(len(f.Path) > 0 && model.HasPaddingMarker(f.Attr, f.Path))
			if claimsPadding {
				// Padding entries MUST NEVER carry dangerous extensions (even when game_pc is enabled).
				if processors.IsDangerousMediaExt(ext) || (hasDistinctRaw && processors.IsDangerousMediaExt(rawExt)) {
					return failResult(negcache.ReasonUnsafePayload, "unsafe_media_payload", "")
				}
				validPad := !info.HasV2() &&
					model.IsValidPaddingFile(f.Attr, parts, f.Length, v1Offset, info.PieceLength, hasSymlink) &&
					(len(f.Path) == 0 || model.IsValidPaddingPath(f.Attr, f.Path))
				if !validPad {
					return failResult(negcache.ReasonUnsafePayload, "invalid_padding_file", "")
				}
				paddingFilesCount++
				paddingBytes += f.Length
				hashFileEntry("file", idx, p, rawJoined, f.Length, f.Attr, true)
				if v1Offset > math.MaxInt64-f.Length {
					return failResult(negcache.ReasonUnsafePayload, "file_size_overflow", "")
				}
				v1Offset += f.Length
				continue
			}

			hashFileEntry("file", idx, p, rawJoined, f.Length, f.Attr, false)
			if !info.HasV2() && f.Length > 0 {
				if v1Offset > math.MaxInt64-f.Length {
					return failResult(negcache.ReasonUnsafePayload, "file_size_overflow", "")
				}
				v1Offset += f.Length
			}
			filesCount++
			if totalSize > math.MaxInt64-f.Length {
				return failResult(negcache.ReasonUnsafePayload, "file_size_overflow", "")
			}
			totalSize += f.Length
			recordNonPaddingEntry(p, rawJoined, ext, rawExt, hasDistinctRaw, f.Length, true, false)
			if p != "" {
				realFilePaths = append(realFilePaths, p)
			}
		}

		// Hybrid torrents carry an additional v1 layout (single-file or multi-file)
		// that v1-only peers read directly. Validate every v1 entry (including root
		// single-file raw info.Name and v1 padding files) against the same safety
		// and independent per-family allowlist rules.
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
				vExt, reason, detail := validateUniversalEntry(vp, vf.Length, vAttr, vHasSymlink)
				if reason != negcache.ReasonNone {
					return failResult(reason, detail, "")
				}
				vHasDistinctRaw := len(rawParts) > 0 && !slices.Equal(rawParts, vParts)
				vRawJoined := ""
				vRawExt := ""
				if vHasDistinctRaw {
					vRawJoined = strings.Join(rawParts, "/")
					var rawReason negcache.Reason
					var rawDetail string
					vRawExt, rawReason, rawDetail = validateUniversalEntry(vRawJoined, vf.Length, vAttr, vHasSymlink)
					if rawReason != negcache.ReasonNone {
						return failResult(rawReason, rawDetail, "")
					}
				}
				claimsPadding := model.HasPaddingMarker(vAttr, vParts) ||
					(len(rawParts) > 0 && model.HasPaddingMarker(vAttr, rawParts))
				if claimsPadding {
					if processors.IsDangerousMediaExt(vExt) || (vHasDistinctRaw && processors.IsDangerousMediaExt(vRawExt)) {
						return failResult(negcache.ReasonUnsafePayload, "unsafe_media_payload", "")
					}
					validPad := !isSingleHybridV1 &&
						strings.Contains(vAttr, "p") &&
						model.IsValidPaddingFile(vAttr, vParts, vf.Length, hybridOffset, info.PieceLength, vHasSymlink) &&
						(len(rawParts) == 0 || model.IsValidPaddingPath(vAttr, rawParts))
					if !validPad {
						return failResult(negcache.ReasonUnsafePayload, "invalid_padding_file", "")
					}
					paddingFilesCount++
					paddingBytes += vf.Length
					hashFileEntry("v1", v1Idx, vp, vRawJoined, vf.Length, vAttr, true)
				} else {
					recordNonPaddingEntry(vp, vRawJoined, vExt, vRawExt, vHasDistinctRaw, vf.Length, false, isSingleHybridV1)
					hashFileEntry("v1", v1Idx, vp, vRawJoined, vf.Length, vAttr, false)
				}
				if vf.Length > 0 {
					if hybridOffset > math.MaxInt64-vf.Length {
						return failResult(negcache.ReasonUnsafePayload, "file_size_overflow", "")
					}
					hybridOffset += vf.Length
				}
				v1Idx++
			}
		}
	}

	fullDigest := hex.EncodeToString(listHasher.Sum(nil))
	summary := buildSummary(fullDigest)

	if summary.HardDropperCount > 0 {
		return failResult(negcache.ReasonUnsafePayload, "unsafe_media_payload", "")
	}

	// Determine independently matched families.
	matched := make([]string, 0, len(allFamilies))
	pcBlockedByVideoLure := false
	for _, fam := range allFamilies {
		if !fam.enabled || !fam.ok {
			continue
		}
		if fam.name == processors.FamilyGamePC {
			// Require genuine PC game payload bytes (never lone non-game carriers
			// such as .docm/.ps1/.url) and block dominant-video + carrier lures
			// across total video bytes in both primary and hybrid v1 trees.
			v2DominantVideo := totalSize > 0 && totalVideoBytes > totalSize/2
			v1DominantVideo := v1TotalSize > 0 && v1TotalVideoBytes > v1TotalSize/2
			if v2DominantVideo || v1DominantVideo {
				pcBlockedByVideoLure = true
				continue
			}
			if totalSize > 0 && fam.payloadBytes > 0 {
				matched = append(matched, fam.name)
			}
			continue
		}
		if totalSize > 0 && fam.payloadBytes > totalSize/2 {
			matched = append(matched, fam.name)
		}
	}

	if len(matched) == 0 {
		anyDangerous := false
		anyUnsupported := false
		for _, fam := range allFamilies {
			if !fam.enabled {
				continue
			}
			if fam.sawDangerous {
				anyDangerous = true
			}
			if fam.sawUnsupportedSide {
				anyUnsupported = true
			}
		}
		// Report unsafe_media_payload when strict families rejected dangerous files
		// OR when a dominant-video + carrier lure was rejected under game_pc.
		if (anyDangerous && !pcFam.enabled) || (pcBlockedByVideoLure && (anyDangerous || summary.CarrierCount > 0)) {
			return failResult(negcache.ReasonUnsafePayload, "unsafe_media_payload", "")
		}
		if anyUnsupported {
			return failResult(negcache.ReasonNoAllowedMedia, "unsupported_media_sidecar", "")
		}
		return failResult(negcache.ReasonNoAllowedMedia, "missing_allowed_media_payload", fullDigest)
	}

	if curationPolicy != nil {
		// Apply full video curation when video matched; apply explicit adult checks
		// for non-video families so video-only dub/fansub rules never drop ebooks/ROMs.
		var dec curation.Decision
		if slices.Contains(matched, processors.FamilyVideo) {
			dec = curationPolicy.EvaluatePreMap(bestName, realFilePaths)
		} else {
			dec = curationPolicy.EvaluatePreMapAdultOnly(bestName, realFilePaths)
		}
		if !dec.Allowed {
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
				FullFileSummary:    summary,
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
		MatchedFamilies:    matched,
		FullFileSummary:    summary,
	}
}
