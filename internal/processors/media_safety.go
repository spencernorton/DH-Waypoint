package processors

import (
	"strings"
	"unicode"
)

var (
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

// IsDangerousMediaExt reports whether ext is an executable, script, or archive
// extension forbidden inside media releases.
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
