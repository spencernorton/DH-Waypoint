package admission

import (
	"path/filepath"
	"slices"
	"strings"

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
	Allowed         bool
	Reason          negcache.Reason
	Detail          string
	PrivacyExcluded bool // true for private/CSAM/banned: never emit to telemetry tap
	PrimaryExt      string
	TotalSize       int64
	FilesCount      int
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
		totalSize     int64
		mediaBytes    int64
		primaryExt    string
		primaryBytes  int64
		filesCount    int
		realFilePaths []string
	)

	checkFile := func(path string, size int64, unsafeAttr bool) (negcache.Reason, string) {
		if unsafeAttr {
			return negcache.ReasonUnsafePayload, "unsafe_file_attributes"
		}
		_, ext, safe := processors.ValidateMediaPath(path)
		if !safe {
			return negcache.ReasonUnsafePayload, "unsafe_media_path"
		}
		if processors.IsDangerousMediaExt(ext) {
			return negcache.ReasonUnsafePayload, "unsafe_media_payload"
		}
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

	if isSingleFile {
		// Single-file torrent.
		if info.Length <= 0 {
			return Stage0Result{
				Allowed: false,
				Reason:  negcache.ReasonNoAllowedMedia,
				Detail:  "zero_size",
			}
		}
		totalSize = info.Length
		filesCount = 1
		reason, detail := checkFile(bestName, info.Length, validated.HasUnsafeFileAttributes())
		if reason != negcache.ReasonNone {
			return Stage0Result{
				Allowed:    false,
				Reason:     reason,
				Detail:     detail,
				PrimaryExt: primaryExt,
				TotalSize:  totalSize,
				FilesCount: filesCount,
			}
		}
	} else {
		realFilePaths = make([]string, 0, len(files))
		for _, f := range files {
			parts := f.BestPath()
			if model.IsPaddingFile(f.Attr, parts) {
				continue
			}
			if f.Length < 0 {
				return Stage0Result{
					Allowed: false,
					Reason:  negcache.ReasonUnsafePayload,
					Detail:  "negative_file_size",
				}
			}
			filesCount++
			totalSize += f.Length
			p := filepath.Join(parts...)
			unsafeAttr := strings.ContainsAny(f.Attr, "xl") || len(f.SymlinkPath) > 0
			reason, detail := checkFile(p, f.Length, unsafeAttr)
			if reason != negcache.ReasonNone {
				return Stage0Result{
					Allowed:    false,
					Reason:     reason,
					Detail:     detail,
					PrimaryExt: primaryExt,
					TotalSize:  totalSize,
					FilesCount: filesCount,
				}
			}
			if p != "" {
				realFilePaths = append(realFilePaths, p)
			}
		}
	}

	if totalSize <= 0 || mediaBytes <= totalSize/2 {
		return Stage0Result{
			Allowed:    false,
			Reason:     negcache.ReasonNoAllowedMedia,
			Detail:     "missing_allowed_media_payload",
			PrimaryExt: primaryExt,
			TotalSize:  totalSize,
			FilesCount: filesCount,
		}
	}

	if curationPolicy != nil {
		if dec := curationPolicy.EvaluatePreMap(bestName, realFilePaths); !dec.Allowed {
			return Stage0Result{
				Allowed:    false,
				Reason:     dec.NegCache,
				Detail:     "curation_" + dec.Reason,
				PrimaryExt: primaryExt,
				TotalSize:  totalSize,
				FilesCount: filesCount,
			}
		}
	}

	return Stage0Result{
		Allowed:    true,
		Reason:     negcache.ReasonNone,
		Detail:     "stage0_pass",
		PrimaryExt: primaryExt,
		TotalSize:  totalSize,
		FilesCount: filesCount,
	}
}

func isZeroHash(h protocol.InfoHash) bool {
	return len(h.Bytes()) == 0
}
