package processors

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spencernorton/DH-Waypoint/internal/model"
)

const (
	FamilyVideo   = "video"
	FamilyAudio   = "audio"
	FamilyBook    = "book"
	FamilyGameROM = "game_rom"
	FamilyGamePC  = "game_pc"

	// Stage0ScannerVersion tags deterministic Stage 0 full-file scans so future
	// rule changes can invalidate stale scan receipts cleanly.
	Stage0ScannerVersion = "stage0-v2"
)

var (
	videoMediaExts = map[string]struct{}{
		"mkv": {}, "mp4": {}, "avi": {}, "mov": {}, "m4v": {},
		"wmv": {}, "webm": {}, "ts": {}, "m2ts": {}, "mpg": {},
		"mpeg": {}, "vob": {}, "flv": {}, "ogm": {},
	}
	audioMediaExts = map[string]struct{}{
		"mp3": {}, "flac": {}, "aac": {}, "ogg": {}, "opus": {},
		"m4a": {}, "m4b": {}, "wav": {}, "alac": {}, "wma": {},
	}
	// Book releases admit standalone ebook formats only; archives and comic
	// containers are held out of the strict book lane.
	bookPayloadExts = map[string]struct{}{
		"epub": {}, "azw3": {}, "mobi": {}, "pdf": {},
	}
	// Console-exclusive ROM formats only. Raw .iso and .bin images are held out
	// of game_rom until full decode + DAT hash verification exists so host
	// malware ISOs can never masquerade as console ROMs.
	gameROMExts = map[string]struct{}{
		"nsp": {}, "xci": {}, "nsz": {}, "xcz": {}, "rvz": {},
		"chd": {}, "cia": {}, "3ds": {}, "nds": {}, "gba": {},
		"gbc": {}, "gb": {}, "nes": {}, "sfc": {}, "smc": {},
		"n64": {}, "z64": {}, "pbp": {}, "cso": {}, "wbfs": {},
		"gdi": {},
	}
	// Hard dropper script/shortcut extensions are forbidden across every family,
	// including game_pc and software.
	hardDropperExts = map[string]struct{}{
		"lnk": {}, "vbs": {}, "vbe": {}, "jse": {}, "wsf": {},
		"wsh": {}, "hta": {}, "pif": {}, "scr": {}, "cpl": {},
		"msc": {},
	}
	// Host executable, script, library, installer, and disk-image carriers
	// forbidden across video, audio, book, and game_rom families.
	hostCarrierExts = map[string]struct{}{
		"exe": {}, "scr": {}, "com": {}, "pif": {}, "bat": {}, "cmd": {},
		"ps1": {}, "vbs": {}, "vbe": {}, "js": {}, "jse": {}, "lnk": {},
		"hta": {}, "msi": {}, "msix": {}, "dll": {}, "cpl": {}, "jar": {},
		"wsf": {}, "wsh": {}, "msc": {}, "scf": {}, "url": {}, "sh": {},
		"apk": {}, "pkg": {}, "appimage": {}, "chm": {}, "reg": {},
		"docm": {}, "xlsm": {}, "pptm": {}, "img": {}, "vhd": {}, "vhdx": {},
		"iso": {}, "dmg": {},
	}
	// PC game payload signals used only when the opt-in game_pc family is
	// explicitly enabled.
	gamePCPayloadExts = map[string]struct{}{
		"exe": {}, "msi": {}, "iso": {}, "bin": {}, "pak": {},
		"vpk": {}, "bsa": {}, "ba2": {}, "rpf": {}, "wad": {},
		"forge": {}, "uasset": {}, "unity3d": {}, "pck": {}, "cas": {},
		"dat": {}, "cab": {}, "arc": {}, "gog": {}, "rar": {},
		"zip": {}, "7z": {}, "sh": {}, "appimage": {}, "dmg": {},
		"pkg": {},
	}
	dangerousMediaExts = map[string]struct{}{
		"exe": {}, "scr": {}, "com": {}, "pif": {}, "bat": {}, "cmd": {},
		"ps1": {}, "vbs": {}, "vbe": {}, "js": {}, "jse": {}, "lnk": {},
		"hta": {}, "msi": {}, "msix": {}, "dll": {}, "cpl": {}, "jar": {},
		"wsf": {}, "wsh": {}, "msc": {}, "scf": {}, "url": {}, "sh": {},
		"apk": {}, "pkg": {}, "appimage": {}, "chm": {}, "reg": {},
		"docm": {}, "xlsm": {}, "pptm": {}, "img": {}, "vhd": {}, "vhdx": {},
		"zip": {}, "zipx": {}, "rar": {}, "7z": {}, "gz": {}, "bz2": {},
		"xz": {}, "iso": {}, "dmg": {},
	}
	allowedMediaSidecarExts = map[string]struct{}{
		"srt": {}, "ass": {}, "ssa": {}, "vtt": {}, "sub": {}, "idx": {},
		"nfo": {}, "txt": {}, "sfv": {}, "md": {}, "jpg": {}, "jpeg": {},
		"png": {}, "webp": {},
	}
	// Passive extras accepted only beside movie or TV video: a separate AC-3
	// track, PGS and SAMI subtitles, and ReScene records.
	videoExtraExts = map[string]struct{}{
		"ac3": {}, "sup": {}, "smi": {}, "srr": {},
	}
	// DVD-Video navigation files have fixed names; nothing else ending in .ifo
	// or .bup qualifies.
	dvdNavigationRe = regexp.MustCompile(`^(?:video_ts|vts_(?:0[1-9]|[1-9][0-9])_0)\.(?:ifo|bup)$`)
	// The records archive.org writes at the top level of every item.
	archiveOrgRecordRe = regexp.MustCompile(`^([a-z0-9][a-z0-9._-]{0,99})_(?:files\.xml|meta\.xml|reviews\.xml|meta\.sqlite)$`)
	archiveVolumeRe    = regexp.MustCompile(`^[rz][0-9]{2,3}$`)
	// Active or container types the shared deny list leaves out because the
	// strict families refuse them as unknown. They matter here only as a hidden
	// inner extension of an extra.
	hiddenActiveExts = map[string]struct{}{
		"website": {}, "webloc": {}, "desktop": {}, "command": {}, "psm1": {},
		"py": {}, "php": {}, "htm": {}, "html": {}, "xhtml": {}, "svg": {},
		"swf": {}, "deb": {}, "rpm": {}, "msp": {}, "tar": {}, "tgz": {},
		"cab": {}, "cbr": {}, "cbz": {}, "torrent": {},
	}
)

// ValidateMediaPath validates a torrent file path against control characters,
// Unicode bidi overrides, path traversal, and Windows drive-letter segments,
// returning the normalized lowercase basename and extension. Shared by both
// admission Stage 0 and processor publication review so both gates enforce
// identical file-safety rules.
func ValidateMediaPath(path string) (base, ext string, safe bool) {
	for _, r := range path {
		if unicode.IsControl(r) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			return "", "", false
		}
	}
	for _, part := range strings.Split(strings.ReplaceAll(path, "\\", "/"), "/") {
		if part == "" || part == "." || part == ".." || strings.Contains(part, ":") {
			return "", "", false
		}
	}
	base = path
	if idx := strings.LastIndexAny(base, "/\\"); idx >= 0 {
		base = base[idx+1:]
	}
	base = strings.ToLower(strings.TrimRight(strings.TrimSpace(base), ". "))
	if base == "" {
		return "", "", false
	}
	if dot := strings.LastIndexByte(base, '.'); dot >= 0 && dot+1 < len(base) {
		ext = base[dot+1:]
	}
	return base, ext, true
}

// IsVideoMediaExt reports whether ext is an admitted video container extension.
func IsVideoMediaExt(ext string) bool {
	_, ok := videoMediaExts[ext]
	return ok
}

// IsAudioMediaExt reports whether ext is an admitted audio container extension.
func IsAudioMediaExt(ext string) bool {
	_, ok := audioMediaExts[ext]
	return ok
}

// IsBookPayloadExt reports whether ext is an admitted standalone ebook format.
func IsBookPayloadExt(ext string) bool {
	_, ok := bookPayloadExts[ext]
	return ok
}

// IsBookSidecarExt reports whether ext is a benign sidecar allowed in book releases.
func IsBookSidecarExt(ext string) bool {
	if IsAllowedMediaSidecarExt(ext) {
		return true
	}
	return ext == "opf"
}

// IsGameROMExt reports whether ext is a console-exclusive ROM format (excludes raw .iso/.bin).
func IsGameROMExt(ext string) bool {
	_, ok := gameROMExts[ext]
	return ok
}

// IsHardDropperExt reports whether ext is an unconditional script/shortcut dropper extension.
func IsHardDropperExt(ext string) bool {
	_, ok := hardDropperExts[ext]
	return ok
}

// IsHostCarrierExt reports whether ext is a host executable, script, library, or disk image.
func IsHostCarrierExt(ext string) bool {
	_, ok := hostCarrierExts[ext]
	return ok
}

// IsGamePCPayloadExt reports whether ext is a recognized PC game installer, archive, or asset container.
func IsGamePCPayloadExt(ext string) bool {
	_, ok := gamePCPayloadExts[ext]
	return ok
}

// IsDangerousMediaExt reports whether ext is an executable, script, or archive
// extension forbidden inside video, audio, book, and game_rom releases.
func IsDangerousMediaExt(ext string) bool {
	_, ok := dangerousMediaExts[ext]
	return ok
}

// IsAllowedMediaSidecarExt reports whether ext is a benign subtitle, image, or
// metadata sidecar allowed alongside primary media files.
func IsAllowedMediaSidecarExt(ext string) bool {
	_, ok := allowedMediaSidecarExts[ext]
	return ok
}

// IsVideoExtraFile reports whether path names a passive extra that may sit
// beside movie or TV video: .ac3, .sup, .smi, .srr, DVD-Video navigation files
// and archive.org item records. It judges the name alone. Callers must also
// establish that the release is movie or TV video and is mostly video by size.
func IsVideoExtraFile(path string) bool {
	base, ext, safe := ValidateMediaPath(path)
	if !safe || !utf8.ValidString(path) || strings.Contains(path, "\\") ||
		strings.ContainsFunc(path, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return false
	}
	parts := strings.Split(path, "/")
	// ValidateMediaPath trims the base name. An extra must not need that.
	if strings.ToLower(parts[len(parts)-1]) != base || model.HasPaddingMarker("", parts) {
		return false
	}
	for _, dir := range parts[:len(parts)-1] {
		if dot := strings.LastIndexByte(strings.TrimRight(dir, ". "), '.'); dot >= 0 && isActiveExt(innerExt(dir[dot+1:])) {
			return false
		}
	}
	var stem string
	if m := archiveOrgRecordRe.FindStringSubmatch(base); m != nil {
		if len(parts) != 1 {
			return false
		}
		stem = m[1]
	} else if dvdNavigationRe.MatchString(base) {
		return true
	} else if _, ok := videoExtraExts[ext]; ok {
		stem = strings.TrimSuffix(base, "."+ext)
	} else {
		return false
	}
	return innerExt(stem) != "" && !hidesExtension(stem)
}

func innerExt(segment string) string {
	return strings.ToLower(strings.TrimFunc(segment, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}))
}

// isActiveExt reports a program, script, link or archive extension.
func isActiveExt(ext string) bool {
	_, hidden := hiddenActiveExts[ext]
	return hidden || IsDangerousMediaExt(ext) || IsHardDropperExt(ext) || IsHostCarrierExt(ext) || archiveVolumeRe.MatchString(ext)
}

// hidesExtension reports a second extension inside the name of an extra. An
// active type is refused at every position, and right before the real
// extension also with a suffix such as "exe-1". A passive file type is refused
// only as the whole last segment, so a codec tag such as "AAC-GROUP" passes.
func hidesExtension(stem string) bool {
	segments := strings.Split(stem, ".")[1:]
	if slices.ContainsFunc(segments, func(s string) bool { return isActiveExt(innerExt(s)) }) {
		return true
	}
	if len(segments) == 0 {
		return false
	}
	last := innerExt(segments[len(segments)-1])
	if end := strings.IndexFunc(last, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }); end > 0 && isActiveExt(last[:end]) {
		return true
	}
	_, extra := videoExtraExts[last]
	return extra || last == "ifo" || last == "bup" || last == "xml" || last == "sqlite" ||
		IsVideoMediaExt(last) || IsAudioMediaExt(last) || IsBookPayloadExt(last) ||
		IsGamePCPayloadExt(last) || IsAllowedMediaSidecarExt(last)
}
