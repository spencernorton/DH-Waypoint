//go:build cataloglab

package parsers

import (
	"slices"
	"strings"
	"testing"
)

// Identifiers use an invented 99999 group and name no real book.
func TestLabExtractAllISBNs(t *testing.T) {
	a13, a10 := "9789999910019", ""
	a13 = validLabISBN(t, a13)
	a10 = isbn13To10(a13)
	b13 := validLabISBN(t, "9789999910020")
	hyphened := a13[:3] + "-" + a13[3:8] + "-" + a13[8:12] + "-" + a13[12:]
	broken := a13[:12] + string('0'+(a13[12]-'0'+1)%10)
	for _, tc := range []struct {
		text    string
		want    []string
		invalid bool
	}{
		{"Title " + a13, []string{a13}, false},
		{"Title " + a13 + " " + a10, []string{a13}, false},
		{"Title " + b13 + " " + a13, []string{a13, b13}, false},
		{"Title (" + hyphened + ")", []string{a13}, false},
		{"Title_ISBN-13_" + a13 + "_2014", []string{a13}, false},
		{"Title ISBN-10: " + a10 + " 1965", []string{a13}, false},
		{"Title isbn" + a10, []string{a13}, false},
		{"Title ISBN " + broken, nil, true},
		{"Title " + broken, nil, true},
		{"Title ISBN 97899", nil, true},
		{"Title x" + a13, nil, false},
		{"Title 1" + a13, nil, false},
		{"Title 2014 1984", nil, false},
	} {
		got, rest, invalid := ExtractAllISBNsLab(tc.text)
		if !slices.Equal(got, tc.want) || invalid != tc.invalid {
			t.Errorf("%q = %v %v, want %v %v", tc.text, got, invalid, tc.want, tc.invalid)
		}
		if !strings.HasPrefix(rest, "Title") || (len(got) > 0 || invalid) && strings.Contains(rest, "99999") {
			t.Errorf("%q left %q", tc.text, rest)
		}
	}
}

func validLabISBN(t *testing.T, s string) string {
	t.Helper()
	for d := byte('0'); d <= '9'; d++ {
		if c := s[:12] + string(d); isValidISBN13(c) {
			return c
		}
	}
	t.Fatal("no check digit")
	return ""
}

func TestLabParseEbookText(t *testing.T) {
	got := ParseEbookLabText("Ann Vale - Night Ferry (2014, EPUB, ger) [Book 2]")
	if got.Text != "Ann Vale - Night Ferry   [Book 2]" || !slices.Equal(got.Languages, []string{"de"}) ||
		!slices.Equal(got.Formats, []string{"epub"}) || !slices.Equal(got.Years, []int{2014}) {
		t.Fatalf("tags = %+v", got)
	}
	if got := ParseEbookLabText("Ann.Vale.Night.Ferry.EPUB-QRST"); strings.Contains(got.Text, "QRST") {
		t.Fatalf("release group kept: %q", got.Text)
	}
	if got := ParseEbookLabText("It (Make It Stick)"); len(got.Languages) != 0 || !strings.Contains(got.Text, "Stick") {
		t.Fatalf("prose read as tags: %+v", got)
	}
}
