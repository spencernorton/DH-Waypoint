//go:build cataloglab

package cataloglab

import (
	"strings"
	"testing"
)

func TestIdentifierNamespaces(t *testing.T) {
	for k, w := range map[string]string{
		"isbn-10": "isbn", "ISBN_13": "isbn", "audible_ASIN": "asin", "EAN": "barcode", "librivox id": "librivox",
		"MB-Release-Group": "mb_release_group", "mb_artist": "mb_artist", "mb recording": "mb_recording",
		"OpenLibraryWork": "ol_work", "OL edition": "ol_edition", "Librivox ebook": "librivox ebook",
	} {
		if IDKind(k) != w || IDKind(w) != w {
			t.Errorf("kind %q -> %q, want %q", k, IDKind(k), w)
		}
	}
}
func TestPayloadLimits(t *testing.T) {
	for _, kind := range []string{"audiobook", "music", "ebook"} {
		for _, bad := range []string{"read.exe\t", "read.exe (1)", "read.pif", "read.msix", "x.msixbundle", "x[1].zip[0]", "disc.lnk/01", "a.bat.mp3", "vendor.appx", "fake.exe\u202e", "a.tar.gz", "x.url", "x.js", strings.Repeat("a", 1025)} {
			if FileProblem(kind, Input{Name: bad}) == "" {
				t.Errorf("%s: accepted %q", kind, bad)
			}
			if FileProblem(kind, Input{Files: []File{{Path: bad + "/read.mp3"}}}) == "" {
				t.Errorf("%s: accepted path %q", kind, bad)
			}
		}
		if FileProblem(kind, Input{Name: "Northland - The Mountain"}) != "" {
			t.Fatal("plain metadata must remain readable")
		}
	}
}
