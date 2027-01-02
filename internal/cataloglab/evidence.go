//go:build cataloglab

package cataloglab

import (
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var unsupportedName = regexp.MustCompile("(?i)[.](?:zip|7z|rar|tar|gz|tgz|bz2|xz|zst|iso|dmg|msi|msp|msix(?:bundle)?|appx(?:bundle)?|appimage|exe|pif|bin|pkg|deb|rpm|apk|scr|cmd|bat|com|dll|cpl|ps1|psm1|vbs|vbe|wsf|wsh|jse?|jar|py|sh|bash|run|pl|php|hta|html?|url|lnk|desktop|webloc|website|torrent|gadget|arj|cab|ace|lzh|lzma|tbz2|txz|zipx|001|r[0-9]{2}|z[0-9]{2})(?:[. /([]|$)")

func unreadable(s string) bool {
	return len(s) > 1024 || !utf8.ValidString(s) || strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) >= 0
}

// Oversize reports input that the name parsers could not read in full.
// A lookup must expose that distinction even when it returns no rows.
func Oversize(in Input) bool {
	if len(in.Name) > 1024 || len(in.Files) > 256 {
		return true
	}
	for _, f := range in.Files {
		if len(f.Path) > 1024 {
			return true
		}
	}
	return false
}

// FileProblem refuses mixed payloads before considering a catalogue identity.
// Without files this is a name-only observation. It provides no evidence that
// the payload passed screening. Only the original admission path can do that.
func FileProblem(category string, in Input) string {
	if unreadable(in.Name) ||
		unsupportedName.MatchString(strings.ReplaceAll(in.Name, "\\", "/")) {
		return "unsupported_file"
	}
	if len(in.Files) > 256 {
		return "over_file_limit"
	}
	for _, f := range in.Files {
		p := strings.ReplaceAll(f.Path, "\\", "/")
		if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, ":\x00") ||
			unreadable(p) || path.Clean(p) != p || strings.HasPrefix(p, "../") ||
			f.Size < 0 || unsupportedName.MatchString(p) {
			return "unsupported_file"
		}
		switch strings.ToLower(path.Ext(p)) {
		case ".epub", ".azw3", ".mobi", ".pdf":
			if category != "ebook" {
				return "unsupported_file"
			}
		case ".m4b", ".aax", ".aa", ".aaxc":
			if category != "audiobook" {
				return "unsupported_file"
			}
		case ".flac", ".mp3", ".ogg", ".oga", ".m4a", ".opus", ".aac", ".alac", ".ape", ".mka", ".wav", ".wma", ".aif", ".aiff", ".dsf", ".dff", ".wv":
			if category != "music" && category != "audiobook" {
				return "unsupported_file"
			}
		default:
			return "unsupported_file"
		}
	}
	return ""
}
