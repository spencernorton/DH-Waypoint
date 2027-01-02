//go:build cataloglab

package ebooks

import (
	"encoding/json"
	"math/rand"
	"strconv"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// All books, people, publishers and identifiers here are invented.

type (
	input = cataloglab.Input
	entry = cataloglab.Entry
	ids   = []cataloglab.ID
)

// isbn builds a checksum-valid ISBN-13 and its ISBN-10 for an invented number.
func isbn(n int) (i13, i10 string) {
	core := "99999" + strconv.Itoa(1000+n)
	sum := 0
	for i, c := range "978" + core {
		sum += int(c-'0') * (1 + 2*(i%2))
	}
	i13 = "978" + core + strconv.Itoa((10-sum%10)%10)
	sum = 0
	for i, c := range core {
		sum += int(c-'0') * (10 - i)
	}
	check := strconv.Itoa((11 - sum%11) % 11)
	if check == "10" {
		check = "X"
	}
	return i13, core + check
}

func i13(n int) string { s, _ := isbn(n); return s }
func i10(n int) string { _, s := isbn(n); return s }

// broken changes only the check digit.
func broken(n int) string {
	s := i13(n)
	return s[:12] + string('0'+(s[12]-'0'+1)%10)
}

func book(work, edition, title, creator string, n int) entry {
	e := entry{Category: category, WorkID: work, EditionID: edition, CreatorID: "c-" + creator, Title: title, Creator: creator}
	if n > 0 {
		e.IDs = ids{{Kind: "isbn", Value: i13(n)}}
	}
	return e
}

func with(e entry, set func(*entry)) entry { set(&e); return e }

func shelf() []entry {
	orchard := book("W1", "E1", "The Glass Orchard", "Ann Vale", 1)
	orchard.Language, orchard.Format, orchard.Date, orchard.Publisher = "en", "epub", "2014-05-01", "Fennel Press"
	orchard.Series, orchard.Volume = "Orchard Cycle", "1"
	german := book("W1", "E2", "Der Glasgarten", "Ann Vale", 2)
	german.Language, german.Format, german.Date, german.Publisher = "de", "epub", "2016", "Birkenfeld Verlag"
	german.Series, german.Volume = "Orchard Cycle", "1"
	gate := book("W2", "E3", "The Salt Gate", "Ann Vale", 3)
	gate.Series, gate.Volume, gate.Date = "Orchard Cycle", "2", "2017"
	return []entry{
		orchard, german, gate,
		book("W3", "E4", "Summary of The Glass Orchard", "Quill Digest", 4),
		book("W4", "E5", "The Glass Orchard", "Bo Reed", 5),
		with(book("W5", "E6", "Ember", "Ann Vale", 6), func(e *entry) { e.Date = "2019" }),
		book("W6", "E7", "Lanterns: The Northern Shore", "Cy Marsh", 7),
		with(book("W7", "E8", "Tidewater: A Novel", "Dee Ó Brannoch", 8), func(e *entry) { e.CreatorAliases = []string{"D. K. Lorne"} }),
		book("W8", "E9", "The Orchard Omnibus", "Ann Vale", 9),
		with(book("M1", "R1", "The Glass Orchard", "Ann Vale", 0), func(e *entry) {
			e.Category, e.IDs = "comic", ids{{Kind: "isbn", Value: i13(90)}}
		}),
	}
}

func files(paths ...string) []cataloglab.File {
	var out []cataloglab.File
	for i, p := range paths {
		out = append(out, cataloglab.File{Path: p, Size: int64(1000 + i)})
	}
	return out
}

func TestMapNames(t *testing.T) {
	for _, tc := range []struct{ name, work, edition, reason string }{
		{"Ann Vale - The Glass Orchard (2014) [EPUB]", "W1", "", "edition_unproved"},
		{"The Glass Orchard - Ann Vale (retail) (epub)", "W1", "", "edition_unproved"},
		{"Vale, Ann - [Orchard Cycle 02] - The Salt Gate.epub", "W2", "", "edition_unproved"},
		{"Ann.Vale.The.Glass.Orchard.2014.RETAIL.ePub.eBook-QRST", "W1", "", "edition_unproved"},
		{"Ann_Vale_-_The_Glass_Orchard_(retail)", "W1", "", "edition_unproved"},
		{"The Salt Gate (Orchard Cycle, #2) - Ann Vale - 2017 - epub", "W2", "", "edition_unproved"},
		{"Orchard Cycle 01 - The Glass Orchard", "W1", "", "edition_unproved"},
		{"Orchard Cycle 02 - The Salt Gate", "", "", "mapper_abstained"}, // too short without an author
		{"Orchard Cycle 02 - Salt Gate, The - A. Vale", "W2", "", "edition_unproved"},
		{"Glass Orchard, The by Ann Vale [English Edition]", "W1", "", "edition_unproved"},
		{"Ann Vale - Der Glasgarten [German]", "W1", "", "edition_unproved"},
		{"D.K. Lorne - Tidewater", "W7", "", "edition_unproved"},
		{"Dee O Brannoch - Tidewater A Novel (mobi)", "W7", "", "edition_unproved"},
		{"Ann Vale - Ember", "W5", "", "edition_unproved"},
		{"Ann Vale - The Glass Orchard ISBN " + i13(1), "W1", "E1", ""},
		{"Ann Vale - The Glass Orchard (ISBN-10: " + i10(1) + ")", "W1", "E1", ""},
		{"Ann Vale - Der Glasgarten " + i10(2) + " " + i13(2), "W1", "E2", ""},
		{"Ann Vale - Ember (Ash Files #1)", "W5", "", "edition_unproved"}, // series not on file
		{"Ann Vale - The Glass Orchard (Fennel Press, 2014) [English] [EPUB]", "W1", "E1", ""},
		{i13(3) + ".epub", "W2", "E3", ""},
		// Edition evidence disagrees, but the work is proved without it.
		{"Ann Vale - The Glass Orchard " + i13(1) + " " + i13(2), "W1", "", "isbn_conflict"},
		{"Ann Vale - The Glass Orchard [French] " + i13(1), "W1", "", "language_conflict"},
		{"Ann Vale - Der Glasgarten " + i13(1), "W1", "", "title_edition_conflict"},
		{"Ann Vale - The Glass Orchard (2011) " + i13(1), "W1", "", "year_conflict"},
		{"Ann Vale - The Glass Orchard [PDF] " + i13(1), "W1", "", "format_conflict"},
		{"Ann Vale - The Glass Orchard " + i13(77), "W1", "", "edition_not_on_file"},
		{"Ann Vale - The Glass Orchard ISBN " + broken(1), "W1", "", "invalid_isbn"},
		// Abstentions.
		{"The Glass Orchard", "", "", "creator_missing"},
		{"Cal Vale - The Glass Orchard", "", "", "creator_conflict"},
		{"Ann Vale - The Glass Orchard Returns", "", "", "unexplained_text"},
		{"Ann Vale - The Glass Orchard 2", "", "", "volume_conflict"},
		{"Ann Vale - The Glass Orchard (Orchard Cycle #2)", "", "", "volume_conflict"},
		{"Ann Vale - Ember 2", "", "", "unexplained_text"},
		{"Ann Vale - Ember Book 2", "", "", "unexplained_text"},
		{"Ann Vale - Ember (Workbook #1)", "", "", "unexplained_text"},
		{"Ann Vale - Ember (Study Guide 1)", "", "", "unexplained_text"},
		{"Ann Vale - Ember (Course 1)", "", "", "unexplained_text"},
		{"Ann Vale - Ember (Issue #3)", "", "", "unexplained_text"},
		{"Ann Vale - The Salt Gate " + i13(1), "", "", "title_conflict"},
		{i13(1) + " " + i13(3), "", "", "identifier_conflict"},
		{"Ann Vale - The Glass Orchard " + i13(90), "", "", "category_conflict"},
		{"[French] " + i13(1), "", "", "language_conflict"},
		{"Study Guide - The Glass Orchard - Ann Vale", "", "", "unexplained_text"},
		{"Cy Marsh - Lanterns", "", "", "subtitle_unconfirmed"},
		{"Ann Vale - The Glass Orch...", "", "", "truncated_evidence"},
		{"Ann Vale - Orchard Cycle 1-3", "", "", "collection"},
		{"Ann Vale - Orchard Cycle Books 1 & 2", "", "", "collection"},
		{"Ann Vale - 4 Novels", "", "", "collection"},
		{"The Glass Orchard Anthology - Ann Vale", "", "", "collection"},
		{i13(9) + ".pdf", "", "", "collection"},
		{"The Glass Orchard Graphic Novel - Ann Vale", "", "", "comic"},
		{"Ann Vale - The Glass Orchard Video Course", "", "", "course"},
		{"Ann Vale - The Glass Orchard.rar", "", "", "unsupported_file"},
		{"Ola Finch - Unlisted Thing", "", "", "no_match"},
	} {
		got := Map(input{Category: category, Name: tc.name, Complete: true}, shelf())
		if got.WorkID != tc.work || got.EditionID != tc.edition || got.Reason != tc.reason {
			t.Errorf("%q = %+v, want work %q edition %q reason %q", tc.name, got, tc.work, tc.edition, tc.reason)
		}
		if (got.Confidence == "none") != (got.WorkID == "") || got.Category != category {
			t.Errorf("%q: inconsistent result %+v", tc.name, got)
		}
	}
}

func TestMapCompanionKeepsItsOwnIdentity(t *testing.T) {
	got := Map(input{Category: category, Name: "Quill Digest - Summary of The Glass Orchard"}, shelf())
	if got.WorkID != "W3" || got.EditionID != "" {
		t.Fatalf("companion = %+v", got)
	}
}

func TestMapStructuredEvidence(t *testing.T) {
	full := input{Category: category, Title: "The Glass Orchard", Creator: "Vale, Ann", Publisher: "Fennel Press", Date: "2014", Language: "eng", Format: "EPUB", Complete: true}
	for _, tc := range []struct {
		name                  string
		change                func(*input)
		work, edition, reason string
	}{
		{"complete edition statement", func(*input) {}, "W1", "E1", ""},
		{"no publisher", func(in *input) { in.Publisher = "" }, "W1", "", "edition_unproved"},
		{"no language", func(in *input) { in.Language = "" }, "W1", "", "edition_unproved"},
		{"other year", func(in *input) { in.Date = "2015" }, "W1", "", "edition_unproved"},
		{"edition id", func(in *input) { in.IDs = ids{{Kind: "isbn", Value: i10(1)}, {Kind: "isbn", Value: i13(1)}} }, "W1", "E1", ""},
		{"print request", func(in *input) { in.Format = "paperback"; in.IDs = ids{{Kind: "isbn", Value: i13(1)}} }, "W1", "", "format_conflict"},
		{"wrong volume", func(in *input) { in.Series, in.Volume = "Orchard Cycle", "Book 2" }, "", "", "volume_conflict"},
		{"wrong series", func(in *input) { in.Series = "Harbour Files" }, "", "", "series_conflict"},
		{"volume range", func(in *input) { in.Volume = "1-3" }, "", "", "collection"},
		{"other author", func(in *input) { in.Creator = "Cal Vale" }, "", "", "creator_conflict"},
		{"name disagrees", func(in *input) { in.Name = "Ann Vale - The Salt Gate" }, "", "", "title_conflict"},
		{"opaque name", func(in *input) { in.Name = "b00417" }, "W1", "E1", ""},
		{"audio evidence", func(in *input) { in.Narrator = "Flo Hart" }, "", "", "category_conflict"},
		{"comic file type", func(in *input) { in.Format = "cbz" }, "", "", "unsupported_format"},
		{"other category", func(in *input) { in.Category = "audiobook" }, "", "", "category_conflict"},
		{"truncated", func(in *input) { in.Truncated = true }, "W1", "", "truncated_evidence"},
	} {
		in := full
		tc.change(&in)
		got := Map(in, shelf())
		if got.WorkID != tc.work || got.EditionID != tc.edition || got.Reason != tc.reason {
			t.Errorf("%s = %+v, want work %q edition %q reason %q", tc.name, got, tc.work, tc.edition, tc.reason)
		}
	}
}

func TestMapFiles(t *testing.T) {
	const name = "Ann Vale - The Glass Orchard"
	for _, tc := range []struct {
		name                  string
		files                 []cataloglab.File
		work, edition, reason string
	}{
		{name, files(name + ".epub"), "W1", "", "edition_unproved"},
		{name, files("The Glass Orchard/The Glass Orchard - Ann Vale.epub", "The Glass Orchard/The Glass Orchard - Ann Vale.mobi"), "W1", "", "edition_unproved"},
		{name, files(i13(1) + ".epub"), "W1", "E1", ""},
		{name, files(i13(1)+".epub", i13(2)+".mobi"), "W1", "", "isbn_conflict"},
		{"ebook", files("Ann Vale/Orchard Cycle/02 - The Salt Gate.epub"), "W2", "", "edition_unproved"},
		{name, files("book.epub"), "W1", "", "edition_unproved"},
		{name, files("Ember.epub"), "", "", "title_conflict"},
		{name, files("Ann Vale - The Salt Gate.epub"), "", "", "title_conflict"},
		{name, files("a.epub", "b.epub"), "", "", "multiple_books"},
		{name, files(name+".epub", "setup.exe"), "", "", "unsupported_file"},
		{name, files(name+".epub", "read.lnk"), "", "", "unsupported_file"},
		{name, files(name + ".epub.zip"), "", "", "unsupported_file"},
		{name, files(name+".epub", "cover.jpg"), "", "", "unsupported_file"},
	} {
		got := Map(input{Category: category, Name: tc.name, Files: tc.files, Complete: true}, shelf())
		if got.WorkID != tc.work || got.EditionID != tc.edition || got.Reason != tc.reason {
			t.Errorf("%q %v = %+v, want work %q edition %q reason %q", tc.name, tc.files, got, tc.work, tc.edition, tc.reason)
		}
	}
}

func TestMapNeverInfersTheOnlyEdition(t *testing.T) {
	only := shelf()[:1]
	got := Map(input{Category: category, Name: "Ann Vale - The Glass Orchard (2014) [EPUB]", Complete: true}, only)
	if got.WorkID != "W1" || got.EditionID != "" || got.Reason != "edition_unproved" {
		t.Fatalf("only edition on file = %+v", got)
	}
}

func TestMapSameTitleAndAuthor(t *testing.T) {
	two := []entry{
		with(book("A", "A1", "Night Ferry", "Ann Vale", 20), func(e *entry) { e.Date = "1991" }),
		with(book("B", "B1", "Night Ferry", "Ann Vale", 21), func(e *entry) { e.Date = "2012" }),
	}
	for name, want := range map[string]string{
		"Ann Vale - Night Ferry":             "",
		"Ann Vale - Night Ferry (2012)":      "B",
		"Ann Vale - Night Ferry (2005)":      "",
		"Ann Vale - Night Ferry " + i13(20):  "A",
		"Ann Vale - Night Ferry [" + i10(21): "B",
	} {
		if got := Map(input{Category: category, Name: name}, two); got.WorkID != want {
			t.Errorf("%q = %+v, want %q", name, got, want)
		}
	}
	// One identifier on two works proves neither of them.
	shared := []entry{book("A", "A1", "Night Ferry", "Ann Vale", 20), book("B", "B1", "Day Ferry", "Ann Vale", 20)}
	if got := Map(input{Category: category, Name: i13(20)}, shared); got.WorkID != "" {
		t.Errorf("shared ISBN = %+v", got)
	}
	if got := Map(input{Category: category, Name: "Ann Vale - Day Ferry " + i13(20)}, shared); got.WorkID != "B" || got.EditionID != "B1" {
		t.Errorf("shared ISBN with title = %+v", got)
	}
}

func TestMapOpenLibraryIDs(t *testing.T) {
	on := []entry{book("OL11W", "OL21M", "Night Ferry", "Ann Vale", 20), book("OL12W", "OL22M", "Night Ferry", "Ann Vale", 21)}
	for _, tc := range []struct {
		ids           ids
		work, edition string
	}{
		{ids{{Kind: "ol_work", Value: "/works/OL12W"}}, "OL12W", ""},
		{ids{{Kind: "ol_edition", Value: "OL21M"}}, "OL11W", "OL21M"},
		{ids{{Kind: "ol_work", Value: "OL12W"}, {Kind: "ol_edition", Value: "OL21M"}}, "", ""},
		{ids{{Kind: "ol_work", Value: "OL99W"}}, "", ""},
	} {
		got := Map(input{Category: category, Name: "Ann Vale - Night Ferry", IDs: tc.ids}, on)
		if got.WorkID != tc.work || got.EditionID != tc.edition {
			t.Errorf("%v = %+v, want %q %q", tc.ids, got, tc.work, tc.edition)
		}
	}
}

func TestMapPeople(t *testing.T) {
	on := []entry{
		book("P1", "", "Winter Ledger", "J. R. Holloway-Price & Mia Tarn", 0),
		with(book("P2", "", "Silver Harbour", "Marta Ruiz Calder", 0), func(e *entry) { e.CreatorAliases = []string{"Ruiz Calder, Marta"} }),
		book("P3", "", "Птичий Остров", "Инна Лесова", 0),
		book("P4", "", "Long Causeway", "Ivo B. Strand", 0),
	}
	for name, want := range map[string]string{
		"J.R. Holloway-Price, Mia Tarn - Winter Ledger": "P1",
		"Mia Tarn - Winter Ledger":                      "P1",
		"Mia Tarn & Otto Grebe - Winter Ledger":         "",
		"Ruiz Calder, Marta - Silver Harbour":           "P2",
		"Инна Лесова - Птичий Остров":                   "P3",
		"Ivo Strand - Long Causeway":                    "P4",
		"Ivo C. Strand - Long Causeway":                 "",
		"Strand - Long Causeway":                        "",
	} {
		if got := Map(input{Category: category, Name: name}, on); got.WorkID != want {
			t.Errorf("%q = %+v, want %q", name, got, want)
		}
	}
}

func TestMapIsOrderIndependentAndPure(t *testing.T) {
	in := input{
		Category: category, Name: "Ann Vale - The Glass Orchard", Complete: true,
		Files: files(i13(1)+".epub", "The Glass Orchard.mobi", "Ann Vale - The Glass Orchard.pdf"),
		IDs:   ids{{Kind: "isbn", Value: i10(1)}, {Kind: "asin", Value: "B0INVENTED"}},
	}
	dump := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	on := shelf()
	wantIn, wantOn, want := dump(in), dump(on), dump(Map(in, on))
	if dump(in) != wantIn || dump(on) != wantOn {
		t.Fatal("Map changed its arguments")
	}
	rng := rand.New(rand.NewSource(1689))
	for range 200 {
		rng.Shuffle(len(on), func(i, j int) { on[i], on[j] = on[j], on[i] })
		rng.Shuffle(len(in.Files), func(i, j int) { in.Files[i], in.Files[j] = in.Files[j], in.Files[i] })
		rng.Shuffle(len(in.IDs), func(i, j int) { in.IDs[i], in.IDs[j] = in.IDs[j], in.IDs[i] })
		if got := dump(Map(in, on)); got != want {
			t.Fatalf("order changed the result: %s, want %s", got, want)
		}
	}
}

func TestMapRepeatedImportIsFresh(t *testing.T) {
	in := input{Category: category, Name: "Ann Vale - The Glass Orchard " + i13(1), Complete: true}
	if got := Map(in, nil); got.WorkID != "" || got.Reason != "no_candidates" {
		t.Fatalf("empty catalogue = %+v", got)
	}
	first := Map(in, shelf())
	if first.EditionID != "E1" || first.Confidence != "high" {
		t.Fatalf("first import = %+v", first)
	}
	fixed := shelf()
	fixed[0].WorkID, fixed[0].EditionID = "W1b", "E1b"
	if got := Map(in, fixed); got.WorkID != "W1b" || got.EditionID != "E1b" {
		t.Fatalf("corrected catalogue = %+v", got)
	}
	if got := Map(in, shelf()); got.WorkID != first.WorkID || got.EditionID != first.EditionID {
		t.Fatalf("repeated import = %+v, want %+v", got, first)
	}
}
