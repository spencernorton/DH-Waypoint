//go:build cataloglab

package ebooks

import (
	"slices"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// All books, people and identifiers here are invented.

func TestSharedClaimIndependentWork(t *testing.T) {
	workID := typed("ol_work", "/works/ol31w")
	editionID := typed("ol_edition", "/books/OL61M")
	number := typed("ISBN-10", i10(61))
	original := copyOf("OL61M", "epub", "en", typed("isbn", i13(61)))
	only := []entry{original}
	other := book("local", "OL62M", "Copper Alibi", "Tora Plume", 62)
	other.IDs = append(other.IDs, workID)
	translation := copyOf("OL63M", "epub", "fr", typed("isbn", i13(63)))
	translation.Title = "Méridien paisible"
	on := []entry{original, translation}
	checkShuffled(t, []editionCase{
		{"agreeing identifiers", input{IDs: ids{workID, editionID}}, on, "OL31W", "OL61M", ""},
		{"work ID survives language", input{Language: "fr", IDs: ids{workID, editionID}}, on, "OL31W", "", "language_conflict"},
		{"work ID survives format", input{Format: "pdf", IDs: ids{workID, number}}, on, "OL31W", "", "format_conflict"},
		{"ISBN alone contradicts format", input{Format: "pdf", IDs: ids{number}}, on, "", "", "format_conflict"},
		{"edition alone contradicts language", input{Language: "fr", IDs: ids{editionID}}, on, "", "", "language_conflict"},
		{"work alias has two owners", input{Format: "pdf", IDs: ids{workID, editionID}}, []entry{original, other}, "", "", "format_conflict"},
		{"translated title and author", input{Title: translation.Title, Creator: translation.Creator, IDs: ids{number}}, on, "OL31W", "", "title_edition_conflict"},
		{"translated title alone", input{Title: translation.Title, IDs: ids{number}}, on, "", "", "title_edition_conflict"},
		{"checksum alone", input{IDs: ids{typed("isbn", broken(61))}}, only, "", "", "no_match"},
		{"damaged number beside edition", input{Name: "ISBN " + broken(61), IDs: ids{workID, editionID}}, only, "OL31W", "", "invalid_isbn"},
	})
}

func TestSharedClaimOwners(t *testing.T) {
	number := typed("isbn", i10(64))
	store := typed("asin", meridianASIN)
	editionID := typed("ol_edition", "/books/ol64m")
	workID := typed("ol_work", "OL31W")
	original := copyOf("OL64M", "epub", "en", typed("isbn", i13(64)), store)
	rival := book("OL65W", "local", "Copper Alibi", "Tora Plume", 0)
	rival.IDs = ids{editionID}
	twin := book("OL66W", "OL64M", original.Title, original.Creator, 0)
	audio := rival
	audio.Category = "audiobook"
	aliasOnly := []entry{original, audio}
	audio.IDs = ids{editionID, typed("audible_asin", meridianASIN), typed("isbn", i13(64))}
	cross := []entry{original, audio}
	shared := []entry{original, rival}
	rival.IDs = ids{number, store}
	products := []entry{original, rival}
	named := func(have ...cataloglab.ID) input { return input{Name: meridian, IDs: have} }
	checkShuffled(t, []editionCase{
		{"observed audiobook ASIN", named(store), cross, "", "", "category_conflict"},
		{"observed audiobook ISBN", named(number), cross, "", "", "category_conflict"},
		{"observed audiobook edition", named(editionID), cross, "", "", "category_conflict"},
		{"unobserved audiobook alias", input{IDs: ids{number, workID}}, aliasOnly, "OL31W", "", "edition_conflict"},
		{"two works claim ISBN", input{IDs: ids{number}}, products, "", "", "ambiguous_work"},
		{"two works claim ASIN", input{IDs: ids{store}}, products, "", "", "ambiguous_work"},
		{"two works claim edition", input{IDs: ids{editionID}}, shared, "", "", "ambiguous_work"},
		{"independent name", named(editionID), shared, "OL31W", "", "edition_conflict"},
		{"independent work ID", input{IDs: ids{number, workID}}, shared, "OL31W", "", "edition_conflict"},
		{"ISBN alone", input{IDs: ids{number}}, shared, "", "", "edition_conflict"},
		{"title alone with ISBN", input{Title: original.Title, IDs: ids{number}}, shared, "", "", "edition_conflict"},
		{"same title and author", named(store), []entry{original, twin}, "", "", "edition_conflict"},
	})
	in := named(editionID, workID)
	in.Category, in.Complete = category, true
	got := Map(in, shared)
	if got.WorkID != original.WorkID || got.EditionID != "" || got.Confidence != "medium" ||
		!slices.Contains(got.Evidence, "ol_work") || slices.Contains(got.Evidence, "ol_edition") {
		t.Errorf("disputed edition evidence = %+v", got)
	}
}

func TestSharedClaimCarriersAndLookalikes(t *testing.T) {
	number := typed("isbn", i13(67))
	printed := typed("asin", i10(67))
	epub := []entry{copyOf("OL67M", "epub", "", number)}
	paper := []entry{copyOf("OL68M", "paperback", "", number)}
	unknown := []entry{copyOf("OL69M", "unlisted binding", "", number)}
	named := func(name string) input { return input{Name: name, IDs: ids{number}} }
	checkShuffled(t, []editionCase{
		{"matching suffix", named(meridian + ".epub"), epub, "OL31W", "OL67M", ""},
		{"PDF suffix", named(meridian + ".pdf"), epub, "OL31W", "", "format_conflict"},
		{"suffix disagrees with field", input{Name: meridian + ".epub", Format: "pdf", IDs: ids{number}}, epub, "OL31W", "", "format_conflict"},
		{"generic label with PDF file", input{Name: meridian, Format: "digital", Files: files(i13(67) + ".pdf")}, epub, "OL31W", "", "format_conflict"},
		{"unknown binding", named(meridian), unknown, "OL31W", "", "format_conflict"},
		{"unknown input format", input{Name: meridian, Format: "unlisted", IDs: ids{number}}, epub, "", "", "unsupported_format"},
		{"print ISBN with EPUB", named(meridian + ".epub"), paper, "OL31W", "", "format_conflict"},
		{"print ASIN with EPUB", input{Name: meridian, Format: "epub", IDs: ids{printed}}, paper, "OL31W", "", "format_conflict"},
		{"print ASIN cannot prove EPUB", input{Name: meridian, IDs: ids{printed}}, epub, "OL31W", "", "edition_unproved"},
		{"study guide", named(meridian + " Study Guide.pdf"), epub, "", "", "unexplained_text"},
		{"companion", named(meridian + " Companion Book.pdf"), epub, "", "", "unexplained_text"},
		{"comic", named(meridian + " Graphic Novel.pdf"), epub, "", "", "comic"},
		{"course", named(meridian + " Lecture Notes.pdf"), epub, "", "", "course"},
		{"truncated name", input{Name: meridian, Truncated: true}, epub, "", "", "truncated_evidence"},
		{"truncated edition", input{Name: meridian, Truncated: true, IDs: ids{number}}, epub, "OL31W", "", "truncated_evidence"},
	})
}

func TestSharedClaimIncomplete(t *testing.T) {
	// checkShuffled sets Complete, so exercise incomplete observations directly.
	on := []entry{copyOf("OL70M", "epub", "en", typed("isbn", i13(70)))}
	in := input{Category: category, Title: on[0].Title, Complete: false}
	if got := Map(in, on); got.WorkID != "" || got.EditionID != "" || got.Reason != "creator_missing" {
		t.Errorf("incomplete name = %+v", got)
	}
	in.Creator = on[0].Creator
	if got := Map(in, on); got.WorkID != "OL31W" || got.EditionID != "" || got.Reason != "edition_unproved" {
		t.Errorf("incomplete statement = %+v", got)
	}
	on[0].WorkID = ""
	in.IDs = on[0].IDs
	if got := Map(in, on); got.WorkID != "" || got.EditionID != "" || got.Reason != "no_candidates" {
		t.Errorf("candidate without work ID = %+v", got)
	}
}

func TestSharedClaimDisputedEditionWithEmptyEditionID(t *testing.T) {
	sharedISBN := typed("isbn", i13(74))
	printASIN := typed("asin", i10(74))
	workA1 := copyOf("OL74M", "epub", "en", sharedISBN, printASIN)
	workA2 := copyOf("OL75M", "epub", "en", sharedISBN)
	workB := copyOf("OL74M", "epub", "en")
	workB.WorkID = "OL32W"
	for _, tc := range []struct {
		label   string
		in      input
		entries []entry
	}{
		{"truncated", input{Category: category, Name: meridian, Truncated: true, Complete: true, IDs: ids{sharedISBN}}, []entry{workA1, workB}},
		{"duplicate isbn across work A editions", input{Category: category, Name: meridian, Complete: true, IDs: ids{sharedISBN}}, []entry{workA1, workA2, workB}},
		{"print asin on disputed edition", input{Category: category, Name: meridian, Complete: true, IDs: ids{printASIN}}, []entry{workA1, workB}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			if got := Map(tc.in, tc.entries); got.WorkID != "" || got.EditionID != "" || got.Reason != "edition_conflict" {
				t.Errorf("%s: got %+v, want abstain edition_conflict", tc.label, got)
			}
		})
	}
}
