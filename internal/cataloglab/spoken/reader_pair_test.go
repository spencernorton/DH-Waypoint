//go:build cataloglab

package spoken

import (
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// All authors, titles, readers, publishers, dates and identifiers are invented.

const tin = "Perrin Oake - The Tin Lighthouse"

// readerPair holds two recordings of one book by different readers, the
// printed book, and an unrelated book by the same author.
func readerPair() []entry {
	base := entry{
		Category: Category, WorkID: "w-tin", CreatorID: "c-oake", Title: "The Tin Lighthouse",
		Creator: "Perrin Oake", Language: "en", Abridgement: "unabridged",
	}
	a, b, text := base, base, base
	a.EditionID, a.Narrator, a.Publisher, a.Date, a.Duration = "e-wren", "Sable Wren", "Gullhouse Audio", "2012-04-05", 32000
	a.IDs = ids("asin", "B0TWNA0001", "librivox", "61001", "ol_edition", "OL61001M", "isbn", "9780000000019")
	b.EditionID, b.Narrator, b.Publisher, b.Date, b.Duration = "e-hale", "Dorrin Hale", "Marl & Finch", "2018-10-11", 35500
	b.IDs = ids("asin", "B0TWNB0002", "librivox", "61002", "ol_edition", "OL61002M")
	text.EditionID, text.Abridgement, text.Format, text.IDs = "e-paper", "", "Hardcover", ids("isbn", "9780000000026")

	other := entry{
		Category: Category, WorkID: "w-salt", CreatorID: "c-oake", EditionID: "e-salt", Title: "Salt Ferries",
		Creator: "Perrin Oake", Narrator: "Dorrin Hale", Language: "en", IDs: ids("asin", "B0TWNC0003"),
	}

	return []entry{a, b, text, other}
}

func pair(edit func(e []entry)) []entry {
	e := readerPair()
	if edit != nil {
		edit(e)
	}

	return e
}

func twin(edit func(*input)) input {
	in := observed(tin)
	if edit != nil {
		edit(&in)
	}

	return in
}

type pairCase struct {
	label   string
	in      input
	entries []entry
	want    want
}

func runPairs(t *testing.T, cases []pairCase) {
	t.Helper()

	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) {
			if c.entries == nil {
				c.entries = readerPair()
			}

			checkShuffled(t, c.in, c.entries, c.want)
		})
	}
}

func onlyWork(reason string) want { return want{"w-tin", "", "", reason} }

func edition(id string) want { return want{"w-tin", id, "", ""} }

func TestReaderPairSeparates(t *testing.T) {
	cases := []pairCase{
		{"reader in the name", observed(tin + " (read by Sable Wren)"), nil, edition("e-wren")},
		{"other reader in the name", observed(tin + " [Dorrin Hale]"), nil, edition("e-hale")},
		{"reader field", twin(func(i *input) { i.Narrator = "Hale, Dorrin" }), nil, edition("e-hale")},
		{"duration and publisher", twin(func(i *input) { i.Duration, i.Publisher = 32040, "Gullhouse Audio" }), nil, edition("e-wren")},
		{"other duration and publisher", twin(func(i *input) { i.Duration, i.Publisher = 35480, "Marl & Finch" }), nil, edition("e-hale")},
		{"publisher and full date", twin(func(i *input) { i.Publisher, i.Date = "Marl & Finch", "2018-10-11" }), nil, edition("e-hale")},
		{"audio isbn", observed(tin, "isbn", "9780000000019"), nil, edition("e-wren")},
		// An extra credit that names no rival recording is no contradiction.
		{"reader and a stranger with publisher", twin(func(i *input) { i.Narrator, i.Publisher = "Sable Wren; Ivo Stell", "Gullhouse Audio" }),
			nil, edition("e-wren")},
		{"abridgement separates one reader", twin(func(i *input) { i.Narrator, i.Abridgement = "Sable Wren", "abridged" }),
			pair(func(e []entry) { e[1].Narrator, e[1].Abridgement = "Sable Wren", "abridged" }), edition("e-hale")},
		{"hyphenated unabridged", twin(func(i *input) { i.Narrator, i.Abridgement = "Sable Wren", "Un-abridged" }),
			pair(func(e []entry) { e[1].Narrator, e[1].Abridgement = "Sable Wren", "abridged" }), edition("e-wren")},
		{"language separates one reader", twin(func(i *input) { i.Narrator, i.Language = "Sable Wren", "German" }),
			pair(func(e []entry) { e[1].Narrator, e[1].Language = "Sable Wren", "de" }), edition("e-hale")},
	}

	for _, kv := range [][3]string{
		{"asin", "B0TWNA0001", "B0TWNB0002"}, {"librivox", "61001", "61002"}, {"ol_edition", "/books/OL61001M", "OL61002M"},
	} {
		cases = append(cases,
			pairCase{kv[0], observed(tin, kv[0], kv[1]), nil, edition("e-wren")},
			pairCase{kv[0] + " of the other", observed(tin, kv[0], kv[2]), nil, edition("e-hale")})
	}

	runPairs(t, cases)
}

func TestReaderPairRefusesEdition(t *testing.T) {
	blankRival := pair(func(e []entry) { e[1].Narrator = "" })

	runPairs(t, []pairCase{
		// Missing or shared evidence.
		{"title only", observed(tin), nil, onlyWork(ReasonEditionUnproved)},
		{"surname of a reader", observed(tin + " (read by Wren)"), nil, onlyWork(ReasonEditionUnproved)},
		{"initial of a reader", observed(tin + " (read by S. Wren)"), nil, onlyWork(ReasonEditionUnproved)},
		{"language and abridgement", observed(tin + " [English] [Unabridged]"), nil, onlyWork(ReasonEditionUnproved)},
		{"duration only", twin(func(i *input) { i.Duration = 32000 }), nil, onlyWork(ReasonEditionUnproved)},
		{"publisher only", twin(func(i *input) { i.Publisher = "Marl & Finch" }), nil, onlyWork(ReasonEditionUnproved)},
		{"year only", observed(tin + " (2018)"), nil, onlyWork(ReasonEditionUnproved)},
		{"rival without a reader", observed(tin + " (read by Sable Wren)"), blankRival, onlyWork(ReasonEditionAmbiguous)},
		{"both readers", observed(tin + " (read by Sable Wren & Dorrin Hale)"), nil, onlyWork(ReasonEditionUnproved)},
		{"equal duration and publisher", twin(func(i *input) { i.Duration, i.Publisher = 32050, "Gullhouse Audio" }),
			pair(func(e []entry) { e[1].Duration, e[1].Publisher = 32100, "Gullhouse Audio" }), onlyWork(ReasonEditionAmbiguous)},
		{"cut file list", twin(func(i *input) { i.Narrator, i.Complete, i.Truncated = "Sable Wren", false, true }), nil,
			onlyWork(ReasonEditionPartial)},

		// Contradictions.
		{"third reader", observed(tin + " (read by Ivo Stell)"), nil, onlyWork(ReasonEditionConflict)},
		{"reader against duration", twin(func(i *input) { i.Narrator, i.Duration = "Sable Wren", 35500 }), nil, onlyWork(ReasonEditionConflict)},
		{"reader against publisher", twin(func(i *input) { i.Narrator, i.Publisher = "Sable Wren", "Marl & Finch" }), nil, onlyWork(ReasonEditionConflict)},
		{"reader against date", twin(func(i *input) { i.Narrator, i.Date = "Dorrin Hale", "2012-04-05" }), nil, onlyWork(ReasonEditionConflict)},
		{"reader against language", twin(func(i *input) { i.Narrator, i.Language = "Sable Wren", "Italian" }), nil, onlyWork(ReasonEditionConflict)},
		{"reader against unlisted language", twin(func(i *input) { i.Narrator, i.Language = "Sable Wren", "Welsh" }), nil, onlyWork(ReasonEditionConflict)},
		{"reader against abridgement", observed(tin + " (Sable Wren) [Abridged]"), nil, onlyWork(ReasonEditionConflict)},
		{"both readers with one publisher", twin(func(i *input) { i.Narrator, i.Publisher = "Sable Wren; Dorrin Hale", "Gullhouse Audio" }),
			nil, onlyWork(ReasonEditionConflict)},
		{"name and field name two readers, one duration and date", twin(func(i *input) {
			i.Name, i.Narrator, i.Duration, i.Date = tin+" [Dorrin Hale]", "Sable Wren", 32000, "2012-04-05"
		}), nil, onlyWork(ReasonEditionConflict)},
		{"both readers with one asin", twin(func(i *input) { i.Narrator, i.IDs = "Sable Wren; Dorrin Hale", ids("asin", "B0TWNA0001") }),
			nil, onlyWork(ReasonEditionConflict)},
		{"name and field give two durations", twin(func(i *input) {
			i.Name, i.Duration, i.Publisher = tin+" 9h 51m", 32000, "Gullhouse Audio"
		}), pair(func(e []entry) { e[1].Publisher = "Gullhouse Audio" }), onlyWork(ReasonEditionConflict)},
		{"year in the name after the date field", twin(func(i *input) {
			i.Name, i.Date, i.Publisher = tin+" (2018)", "2012-04-05", "Gullhouse Audio"
		}), pair(func(e []entry) { e[1].Publisher = "Gullhouse Audio" }), onlyWork(ReasonEditionConflict)},
	})
}

func TestReaderPairIdentifiers(t *testing.T) {
	var cases []pairCase

	for at, kv := range [][3]string{{"asin", "B0TWNA0001", "B0TWNB0002"}, {"librivox", "61001", "61002"}, {"ol_edition", "OL61001M", "OL61002M"}} {
		kind, one, two := kv[0], kv[1], kv[2]
		shared := pair(func(e []entry) { e[1].IDs[at].Value = one })
		revoked := pair(func(e []entry) { e[0].IDs, e[1].IDs = nil, nil })
		unproved := ReasonEditionAmbiguous

		if kind == librivoxKind { // a number on two recordings is refused as a whole
			unproved = ReasonEditionUnproved
		}

		cases = append(cases,
			pairCase{kind + " of both", observed(tin, kind, one, kind, two), nil, onlyWork(ReasonEditionConflict)},
			pairCase{kind + " against reader", observed(tin+" (read by Dorrin Hale)", kind, one), nil, onlyWork(ReasonEditionConflict)},
			pairCase{kind + " shared", observed(tin, kind, one), shared, onlyWork(unproved)},
			pairCase{kind + " shared, reader decides", observed(tin+" (read by Dorrin Hale)", kind, one), shared, edition("e-hale")},
			pairCase{kind + " revoked", observed(tin, kind, one), revoked, onlyWork(ReasonEditionUnproved)},
			pairCase{kind + " revoked, reader decides", observed(tin+" (read by Sable Wren)", kind, one), revoked, edition("e-wren")},
			pairCase{kind + " of another kind", observed(tin, "catalog_number", one), nil, onlyWork(ReasonEditionUnproved)},
		)
	}

	runPairs(t, append(cases,
		pairCase{"asin against librivox", observed(tin, "asin", "B0TWNA0001", "librivox", "61002"), nil, onlyWork(ReasonEditionConflict)},
		pairCase{"asin of another book", observed(tin, "asin", "B0TWNC0003"), nil, want{"", "", None, ReasonIDConflict}},
	))
}

// The number of a printed or electronic book names no recording.
func TestReaderPairReadableFormats(t *testing.T) {
	for _, format := range []string{"Hardcover", "Mass Market Paperback", "EPUB", "E-Book", "Kindle Edition", "Large Print", "Softcover", "Softback", "fb2"} {
		t.Run(format, func(t *testing.T) {
			rows := pair(func(e []entry) { e[2].Format = format })
			for _, r := range [][]entry{rows, rows[2:]} {
				checkShuffled(t, observed(tin, "isbn", "9780000000026"), r, onlyWork(ReasonEditionUnproved))
				checkShuffled(t, observed("upload", "isbn", "9780000000026"), r, want{"", "", None, ReasonTitleUnproved})
			}

			checkShuffled(t, observed(tin+" (read by Dorrin Hale)", "isbn", "9780000000026"), rows, edition("e-hale"))

			// Also listed on a recording, the number stays without force.
			rows[0].IDs = ids("isbn", "9780000000026")
			checkShuffled(t, observed(tin, "isbn", "9780000000026"), rows, onlyWork(ReasonEditionUnproved))

			in := observed(tin+" (read by Dorrin Hale)", "isbn", "9780000000026")
			in.Format = format
			checkShuffled(t, in, rows, want{"", "", None, ReasonNotAudio})
		})
	}
}

func TestReaderPairOtherMedia(t *testing.T) {
	files := func(name string, paths ...string) input {
		in := observed(name)
		in.Files = audio(paths...)

		return in
	}
	uncategorised := func(name string) input { return input{Name: name, Complete: true} }
	refuse := func(reason string) want { return want{"", "", None, reason} }

	runPairs(t, []pairCase{
		{"video name", uncategorised("The Tin Lighthouse (2018) [1080p] [BluRay] [x265]"), nil, refuse(ReasonNotAudio)},
		{"video name with author", uncategorised(tin + " (2018) [1080p] [WEB-DL]"), nil, refuse(ReasonNotAudio)},
		{"video name filed as audiobook", observed(tin + " (2018) [1080p] [BluRay]"), nil, refuse(ReasonVideo)},
		{"video name with a reader as actor", observed(tin + " (Sable Wren) [2160p] [HEVC]"), nil, refuse(ReasonVideo)},
		{"video extension", observed(tin + " (Sable Wren).mkv"), nil, refuse(ReasonVideo)},
		{"songs", files("Nell Farrow - Harbour Songs", "01 - Tin Roof.flac", "02 - Lighthouse.flac"), nil, refuse(ReasonTitleUnproved)},
		{"song with the title", files("Nell Farrow - The Tin Lighthouse", "01 - The Tin Lighthouse.flac", "02 - Low Tide.flac"), nil, refuse("*")},
		{"music category", input{Name: tin, Category: "music", Complete: true}, nil, refuse(ReasonCategory)},
		{"soundtrack", observed(tin + " (Original Soundtrack)"), nil, refuse(ReasonMusic)},
		{"podcast episode", observed(tin + " (Podcast, Episode 12) (Sable Wren)"), nil, refuse(ReasonPodcast)},
		{"podcast files", files(tin, "Episode 1 - Fog.mp3", "Episode 2 - Gulls.mp3"), nil, refuse(ReasonPodcast)},
		{"lecture", observed(tin + " (Lecture) (Sable Wren)"), nil, refuse(ReasonCourse)},
		{"course files", files(tin, "Lecture 01 - Fog.mp3", "Lecture 02 - Gulls.mp3"), nil, refuse(ReasonCourse)},
		// Chapters may read like an album. They neither refuse the book nor
		// choose a recording.
		{"chapters like tracks", files(tin, "01 - Harbour Song.mp3", "02 - Low Tide Blues.mp3", "03 - Dorrin Hale.mp3"), nil,
			onlyWork(ReasonEditionUnproved)},
		{"chapters like tracks with a reader", files(tin+" (read by Sable Wren)", "01 - Harbour Song.mp3", "02 - Low Tide Blues.mp3"), nil,
			edition("e-wren")},
		{"chapter named like a reader, no author", files("The Tin Lighthouse", "01 - Fog.mp3", "02 - Dorrin Hale.mp3"), nil,
			refuse(ReasonAuthorUnproved)},
		{"chapter named like the rival beside an asin", func() input {
			in := files(tin+" (read by Sable Wren)", "01 - Fog.mp3", "02 - Dorrin Hale.mp3")
			in.IDs = ids("asin", "B0TWNA0001")

			return in
		}(), nil, edition("e-wren")},
		{"every file names the reader", files(tin, "01 - Dorrin Hale.mp3", "02 - Dorrin Hale.mp3"), nil, edition("e-hale")},
		{"song by a namesake", uncategorised("Dorrin Hale - The Tin Lighthouse [FLAC]"), nil, refuse("*")},
		{"readable file", func() input {
			in := observed(tin + " (read by Sable Wren)")
			in.Files = []cataloglab.File{{Path: "The Tin Lighthouse.epub", Size: 1 << 20}}

			return in
		}(), nil, refuse(ReasonNotAudio)},
		// Additional spoken-word edge cases:
		{"uncategorised title read by narrator with mp3 format", input{
			Title:    "The Tin Lighthouse (read by Dorrin Hale)",
			Format:   "mp3",
			Complete: true,
		}, nil, edition("e-hale")},
		{"repeated narrator in single file does not prove edition", files(tin, "Dorrin Hale - Dorrin Hale.mp3", "Fog.mp3"), nil,
			onlyWork(ReasonEditionUnproved)},
		{"video tag in stem rejects work", files(tin, "[1080p].mp3"), nil, refuse(ReasonVideo)},
		{"conflicting durations in name reject edition", observed(tin + " (Sable Wren) 9h51m 8h53m"), nil,
			onlyWork(ReasonEditionConflict)},
		{"bracketed un-abridged distinguishes same-reader twins", observed(tin + " (Sable Wren) [Un-abridged]"),
			pair(func(e []entry) {
				e[0].Abridgement = "unabridged"
				e[1].Narrator = e[0].Narrator
				e[1].Abridgement = "abridged"
			}), edition("e-wren")},
	})
}
