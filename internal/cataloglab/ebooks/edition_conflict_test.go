//go:build cataloglab

package ebooks

import (
	"math/rand"
	"slices"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// All books, people and identifiers here are invented.

const (
	meridian     = "Ola Finch - Quiet Meridian"
	meridianASIN = "B0QUIET002"
	harbourASIN  = "B0LOUDH001"
	unknownASIN  = "B0UNKNOWN1"
)

func typed(kind, value string) cataloglab.ID { return cataloglab.ID{Kind: kind, Value: value} }

// copyOf is one edition of the same invented work.
func copyOf(edition, format, lang string, have ...cataloglab.ID) entry {
	e := book("OL31W", edition, "Quiet Meridian", "Ola Finch", 0)
	e.Format, e.Language, e.IDs = format, lang, have
	return e
}

type editionCase struct {
	name                  string
	in                    input
	on                    []entry
	work, edition, reason string
}

// checkShuffled maps every case under many catalogue and identifier orders.
func checkShuffled(t *testing.T, cases []editionCase) {
	t.Helper()
	rng := rand.New(rand.NewSource(1689))
	for _, tc := range cases {
		in, on := tc.in, slices.Clone(tc.on)
		in.Category, in.Complete, in.IDs = category, true, slices.Clone(tc.in.IDs)
		for range 40 {
			got := Map(in, on)
			if got.WorkID != tc.work || got.EditionID != tc.edition || got.Reason != tc.reason {
				t.Errorf("%s = %+v, want work %q edition %q reason %q (catalogue %+v)", tc.name, got, tc.work, tc.edition, tc.reason, on)
				break
			}
			rng.Shuffle(len(on), func(i, j int) { on[i], on[j] = on[j], on[i] })
			rng.Shuffle(len(in.IDs), func(i, j int) { in.IDs[i], in.IDs[j] = in.IDs[j], in.IDs[i] })
		}
	}
}

// Each edition records only some kinds of identifier.
func sparseEditions() []entry {
	harbour := book("OL32W", "OL44M", "Loud Harbour", "Ola Finch", 33)
	harbour.IDs = append(harbour.IDs, typed("asin", harbourASIN))
	return []entry{
		copyOf("OL41M", "", "en", typed("isbn", i13(30))),
		copyOf("OL42M", "", "", typed("asin", meridianASIN)),
		copyOf("OL43M", "", "", typed("isbn", i13(32))),
		harbour,
	}
}

func TestEditionIdentifierExcludesRivals(t *testing.T) {
	on := sparseEditions()
	named := func(have ...cataloglab.ID) input { return input{Name: meridian, IDs: have} }
	bare := func(have ...cataloglab.ID) input { return input{IDs: have} }
	checkShuffled(t, []editionCase{
		{"ISBN alone", named(typed("isbn", i13(30))), on, "OL31W", "OL41M", ""},
		{"ASIN alone", named(typed("asin", meridianASIN)), on, "OL31W", "OL42M", ""},
		{"Open Library edition alone", named(typed("ol_edition", "OL43M")), on, "OL31W", "OL43M", ""},
		{"shared spellings of the kinds", named(typed("ISBN-13", i13(30)), typed("Open Library Edition", "/books/OL41M")), on, "OL31W", "OL41M", ""},
		{"known ISBN and unknown ASIN", named(typed("isbn", i13(30)), typed("asin", unknownASIN)), on, "OL31W", "OL41M", ""},

		{"ISBN and ASIN of two editions", named(typed("isbn", i13(30)), typed("asin", meridianASIN)), on, "OL31W", "", "edition_ambiguous"},
		{"ISBN and edition ID of two editions", named(typed("isbn", i13(30)), typed("ol_edition", "OL42M")), on, "OL31W", "", "ol_edition_conflict"},
		{"ASIN and edition ID of two editions", named(typed("asin", meridianASIN), typed("ol_edition", "OL43M")), on, "OL31W", "", "ol_edition_conflict"},
		{"two editions without a name", bare(typed("isbn", i13(30)), typed("asin", meridianASIN)), on, "OL31W", "", "edition_ambiguous"},
		{"two ISBNs without a name", bare(typed("isbn", i13(30)), typed("isbn", i13(32))), on, "OL31W", "", "isbn_conflict"},

		{"ISBNs of two works", named(typed("isbn", i13(30)), typed("isbn", i13(33))), on, "", "", "identifier_conflict"},
		{"ASINs of two works", named(typed("asin", meridianASIN), typed("asin", harbourASIN)), on, "", "", "identifier_conflict"},
		{"ISBN and ASIN of two works", bare(typed("isbn", i13(30)), typed("asin", harbourASIN)), on, "", "", "identifier_conflict"},
		{"ISBN and edition ID of two works", bare(typed("isbn", i13(30)), typed("ol_edition", "OL44M")), on, "", "", "identifier_conflict"},

		{"holder in another language", input{Name: meridian + " [French]", IDs: ids{typed("isbn", i13(30))}}, on, "OL31W", "", "language_conflict"},
	})
}

func TestEditionSplitIsNeverHighConfidence(t *testing.T) {
	in := input{Category: category, Name: meridian, Complete: true, IDs: ids{typed("isbn", i13(30))}}
	if got := Map(in, sparseEditions()); got.EditionID != "OL41M" || got.Confidence != "high" {
		t.Errorf("one identifier = %+v", got)
	}
	in.IDs = append(in.IDs, typed("asin", meridianASIN))
	if got := Map(in, sparseEditions()); got.WorkID != "OL31W" || got.EditionID != "" || got.Confidence != "medium" {
		t.Errorf("two editions = %+v", got)
	}
}

func TestEditionDuplicatesSharingAnIdentifier(t *testing.T) {
	const store = "B0DOUBLE01"
	shared := typed("isbn", i13(40))
	on := []entry{copyOf("E1", "", "en", shared, typed("asin", store)), copyOf("E2", "", "", shared)}
	french := []entry{on[0], copyOf("E2", "", "fr", shared)}
	spelled := []entry{copyOf("OL45M", "", "", shared), copyOf("/books/OL45M", "", "en", shared)}
	rows := []entry{copyOf("E1", "", "en", shared), copyOf("E1", "", "", shared)}
	rows[1].Date = "2014"
	checkShuffled(t, []editionCase{
		{"shared ISBN", input{Name: meridian, IDs: ids{shared}}, on, "OL31W", "", "edition_ambiguous"},
		{"unique ASIN decides", input{Name: meridian, IDs: ids{shared, typed("asin", store)}}, on, "OL31W", "E1", ""},
		{"contradicted holder is not replaced", input{Name: meridian + " [French]", IDs: ids{shared, typed("asin", store)}}, on, "OL31W", "", "language_conflict"},
		{"contradicted holder is not replaced by a stated rival", input{Name: meridian + " [French]", IDs: ids{shared, typed("asin", store)}}, french, "OL31W", "", "language_conflict"},
		{"silent rival does not win", input{Name: meridian + " [French]", IDs: ids{shared}}, on, "OL31W", "", "edition_ambiguous"},
		{"rival without an ASIN does not win", input{Name: meridian, IDs: ids{shared, typed("asin", unknownASIN)}}, on, "OL31W", "", "edition_ambiguous"},
		{"stated language decides", input{Name: meridian + " [French]", IDs: ids{shared}}, french, "OL31W", "E2", ""},
		{"two spellings of one edition", input{Name: meridian, IDs: ids{shared}}, spelled, "OL31W", "OL45M", ""},
		{"reason does not depend on row order", input{Name: meridian + " (2011) [French]", IDs: ids{shared}}, rows, "OL31W", "", "language_conflict"},
	})
}

func TestEditionIdentifierMustFitItsType(t *testing.T) {
	stated, printed := typed("isbn", i13(50)), typed("asin", i10(50))
	epub := []entry{copyOf("E1", "epub", "", stated)}
	paper := []entry{copyOf("E1", "paperback", "", stated)}
	kindle := []entry{copyOf("E1", "kindle", "", typed("asin", meridianASIN))}
	audio := copyOf("A1", "", "", typed("audible_asin", meridianASIN))
	audio.Category, audio.WorkID = "audiobook", "A31"
	checkShuffled(t, []editionCase{
		{"e-book ISBN", input{Name: meridian, IDs: ids{stated}}, epub, "OL31W", "E1", ""},
		{"print ASIN beside the ISBN", input{Name: meridian, IDs: ids{stated, printed}}, epub, "OL31W", "E1", ""},
		{"print ASIN observed", input{Name: meridian, IDs: ids{printed}}, epub, "OL31W", "", "edition_unproved"},
		{"print ASIN on file", input{Name: meridian, IDs: ids{stated}}, []entry{copyOf("E1", "epub", "", printed)}, "OL31W", "", "edition_unproved"},
		{"ISBN of a print edition", input{Name: meridian, IDs: ids{stated}}, paper, "OL31W", "", "format_conflict"},
		{"print edition stated as print", input{Name: meridian, Format: "paperback", IDs: ids{printed}}, paper, "OL31W", "E1", ""},

		{"Kindle ASIN", input{Name: meridian, IDs: ids{typed("ASIN", "b0quiet002")}}, kindle, "OL31W", "E1", ""},
		{"Audible ASIN observed", input{Name: meridian, IDs: ids{typed("audible_asin", meridianASIN)}}, kindle, "OL31W", "", "edition_unproved"},
		{"Audible ASIN on file", input{Name: meridian, IDs: ids{typed("asin", meridianASIN)}}, []entry{copyOf("E1", "", "", typed("Audible ASIN", meridianASIN))}, "OL31W", "", "edition_not_on_file"},
		{"ASIN of an audiobook", input{Name: meridian, IDs: ids{typed("asin", meridianASIN)}}, append([]entry{audio}, epub...), "", "", "category_conflict"},

		{"barcode is not an ISBN", input{Name: meridian, IDs: ids{typed("ean", i13(50))}}, epub, "OL31W", "", "edition_unproved"},
		{"malformed ASIN beside the ISBN", input{Name: meridian, IDs: ids{stated, typed("asin", "1234")}}, epub, "OL31W", "", "invalid_isbn"},
	})
}

func TestDisputeEditionClaims(t *testing.T) {
	given := input{Name: meridian, IDs: []cataloglab.ID{typed("isbn", i13(30))}}
	var cases []editionCase
	for _, f := range []string{"softcover", "soft cover", "trade cloth", "unclassified binding", "audiocassette", "paperback"} {
		on := sparseEditions()
		on[0].Format = f
		cases = append(cases, editionCase{f, given, on, "OL31W", "", "format_conflict"})
	}
	for _, cat := range []string{"ebook", "audiobook", "music"} {
		for _, v := range []string{"OL41M", "/books/ol41m", "typed"} {
			e := book("OL39W", v, "Rosewater Haze", "Indigo Dune", 0)
			e.Category = cat
			if v == "typed" {
				e.IDs = append(e.IDs, typed("ol_edition", "OL41M"))
			}
			cases = append(cases, editionCase{cat + v, given, append(sparseEditions(), e), "OL31W", "", "edition_conflict"})
		}
	}
	checkShuffled(t, cases)
}
