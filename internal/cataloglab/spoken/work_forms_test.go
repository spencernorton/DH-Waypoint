//go:build cataloglab

package spoken

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// All authors, titles, readers, publishers and identifiers are invented.

// formCase is one observation against a small catalogue.
type formCase struct {
	label   string
	in      input
	entries []entry
	want    want
}

func runForms(t *testing.T, cases []formCase) {
	t.Helper()

	for _, c := range cases {
		t.Run(c.label, func(t *testing.T) { checkShuffled(t, c.in, c.entries, c.want) })
	}
}

// volume returns one work with one edition.
func volume(work, title, creator string, edits ...func(*entry)) entry {
	e := entry{Category: Category, WorkID: work, EditionID: "e-" + work, Title: title, Creator: creator, Language: "en"}
	for _, edit := range edits {
		edit(&e)
	}

	return e
}

func readBy(narrator string) func(*entry) { return func(e *entry) { e.Narrator = narrator } }

func placed(series, volume string) func(*entry) {
	return func(e *entry) { e.Series, e.Volume = series, volume }
}

func alias(titles ...string) func(*entry) { return func(e *entry) { e.TitleAliases = titles } }

func fields(title, creator string, edits ...func(*input)) input {
	in := input{Name: "upload", Category: Category, Complete: true, Title: title, Creator: creator}
	for _, edit := range edits {
		edit(&in)
	}

	return in
}

// proven is a work without a proven edition.
func proven(work, confidence string) want { return want{work, "", confidence, ReasonEditionUnproved} }

func refused(reason string) want { return want{"", "", None, reason} }

func TestBibliographicCredits(t *testing.T) {
	marsh := func(creator string, edits ...func(*entry)) []entry {
		return []entry{volume("w", "Marsh Lanterns", creator, edits...)}
	}
	dated := func(e *entry) { e.Date, e.Publisher = "1999-04-01", "Quillwave" }

	runForms(t, []formCase{
		{"dated catalogue credit", observed("Edda Vane - Marsh Lanterns"), marsh("Vane, Edda, 1861-1932"), proven("w", High)},
		{"open dates in the catalogue", observed("Edda Vane - Marsh Lanterns"), marsh("Vane, Edda, 1961-"), proven("w", High)},
		{"born and approximate", observed("Edda Vane - Marsh Lanterns"), marsh("Vane, Edda, b. ca. 1861"), proven("w", High)},
		{"dates and role", observed("Edda Vane - Marsh Lanterns"), marsh("Vane, Edda, 1861-1932, author"), proven("w", High)},
		{"two dated people", observed("Edda Vane & Mina Roe - Marsh Lanterns"), marsh("Vane, Edda, 1861-1932, Roe, Mina, 1870-1940"), proven("w", High)},
		{"initials with their expansion", observed("Edda Mary Vane - Marsh Lanterns"), marsh("Vane, E. M. (Edda Mary), 1861-1932"), proven("w", High)},
		{"surname of several words", observed("van der Roe, Mina Jo - Marsh Lanterns"), marsh("van der Roe, Mina Jo, 1870-1940"), proven("w", High)},
		{"dated release name", observed("Vane, Edda, 1861-1932 - Marsh Lanterns"), marsh("Edda Vane"), proven("w", High)},
		{"early dates in a release name", observed("Vane, Edda, 1761-1832 - Marsh Lanterns"), marsh("Edda Vane"), proven("w", High)},
		{"dates in brackets", observed("Edda Vane (1761-1832) - Marsh Lanterns"), marsh("Edda Vane"), proven("w", High)},
		{"open date in a release name", observed("Vane, Edda, 1761- - Marsh Lanterns"), marsh("Edda Vane"), proven("w", High)},
		{"dated field", fields("Marsh Lanterns", "Vane, Edda, 1761-1832"), marsh("Edda Vane"), proven("w", High)},
		{"dated on both sides", fields("Marsh Lanterns", "Vane, Edda, 1861-1932"), marsh("Vane, Edda, 1861-1932"), proven("w", High)},
		// Life dates say nothing about the recording.
		{"death after the edition", observed("Vane, Edda, 1921-2011 - Marsh Lanterns (read by Petra Lund)"), marsh("Edda Vane", readBy("Petra Lund"), dated), want{"w", "e-w", "", ""}},
		{"death in the edition year", observed("Vane, Edda, 1921-1999 - Marsh Lanterns [Quillwave]"), marsh("Edda Vane", dated), proven("w", High)},
		// Misleading credits.
		{"surname alone", observed("Vane - Marsh Lanterns"), marsh("Vane, Edda, 1861-1932"), refused(ReasonAuthorUnproved)},
		{"given name alone", observed("Edda - Marsh Lanterns"), marsh("Vane, Edda, 1861-1932"), refused("*")},
		{"other person with the surname", observed("Vane, Olga, 1861-1932 - Marsh Lanterns"), marsh("Vane, Edda, 1861-1932"), refused("*")},
		{"translator is not the author", observed("Mina Roe - Marsh Lanterns"), marsh("Vane, Edda, 1861-1932; Roe, Mina, 1870-1940, translator"), refused("*")},
		{"a period is not a life", observed("Edda Vane - 1914-1984 - Marsh Lanterns Besieged"), marsh("Edda Vane"), refused("*")},
		{"title year inside life dates", observed("Ola Brandt, 1911-1987 - Cinder Court"), []entry{volume("w", "1987", "Ola Brandt")}, refused("*")},
		{"life dates are no title", observed("Ola Brandt, 1911-1987"), []entry{volume("w", "1987", "Ola Brandt")}, refused("*")},
	})
}

// Without dates and roles a credit is read as before.
func TestPlainCreditsAreUnchanged(t *testing.T) {
	for _, credit := range []string{
		"", "Edda Vane", "Vane, Edda", "Edda Vane, Mina Roe", "Vane, E. M.", "Edda Vane & Mina Roe", "Roe, Mina; Vane, Edda", "Edda Vane, Jr.",
		"Edda Vane (with Mina Roe & Ed Fenn), Ola Brandt", "Ola Brandt, Mina Roe and Ed Fenn", "van der Roe, Mina", "Unknown", "Ола Брандт",
	} {
		if got, want := authorsOf(credit), people(credit); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %v, want %v", credit, got, want)
		}
	}
}

func TestAbbreviatedGivenNames(t *testing.T) {
	marsh := func(creator string, edits ...func(*entry)) []entry {
		return []entry{volume("w", "Marsh Lanterns", creator, edits...)}
	}
	salt := func(edits ...func(*entry)) []entry { return []entry{volume("w", "Salt", "Maren Kay Orrin", edits...)} }

	runForms(t, []formCase{
		{"every initial", observed("M. K. Orrin - Marsh Lanterns"), marsh("Maren Kay Orrin"), proven("w", Medium)},
		{"joined initials, surname first", observed("Orrin, M.K. - Marsh Lanterns"), marsh("Maren Kay Orrin"), proven("w", Medium)},
		{"initials in the catalogue", observed("Maren Kay Orrin - Marsh Lanterns"), marsh("Orrin, M. K."), proven("w", Medium)},
		{"initials in a field", fields("Marsh Lanterns", "Orrin, M. K."), marsh("Maren Kay Orrin"), proven("w", Medium)},
		{"written abbreviation", observed("Wm. Vane - Marsh Lanterns"), marsh("William Vane"), proven("w", Medium)},
		{"abbreviation, surname first", observed("Vane, Chas. - Marsh Lanterns"), marsh("Charles Vane"), proven("w", Medium)},
		{"abbreviation and initial", observed("Geo. T. Vane - Marsh Lanterns"), marsh("George Thomas Vane"), proven("w", Medium)},
		{"initials that look like an abbreviation", observed("WM Vane - Marsh Lanterns"), marsh("W. M. Vane"), proven("w", High)},
		{"initials and reader for a short title", observed("M. K. Orrin - Salt (read by Petra Lund)"), salt(readBy("Petra Lund")), want{"w", "e-w", Medium, ""}},
		// Misleading.
		{"one initial", observed("M. Orrin - Marsh Lanterns"), marsh("Maren Kay Orrin"), refused(ReasonAuthorUnproved)},
		{"one initial of a short name", observed("M. Orrin - Marsh Lanterns"), marsh("Maren Orrin"), refused(ReasonAuthorUnproved)},
		{"initials with a short title", observed("M. K. Orrin - Salt"), salt(), refused(ReasonAuthorUnproved)},
		{"another middle initial", observed("M. J. Orrin - Marsh Lanterns"), marsh("Maren Kay Orrin"), refused("*")},
		{"too many initials", observed("M. K. T. Orrin - Marsh Lanterns"), marsh("Maren Kay Orrin"), refused("*")},
		{"initials of two people", observed("M. K. Orrin - Marsh Lanterns"),
			append(marsh("Maren Kay Orrin"), volume("w2", "Marsh Lanterns", "Milo Kurt Orrin")), refused(ReasonAmbiguousWork)},
		{"abbreviation of another name", observed("Wm. Vane - Marsh Lanterns"), marsh("Walter Vane"), refused("*")},
		{"missing middle name", observed("Edda Vane - Marsh Lanterns"), marsh("Edda Mary Vane"), refused("*")},
		// An initial is no proof of a reader, so it never names an edition.
		{"reader with initials", observed("Maren Kay Orrin - Marsh Lanterns (read by P. J. Lund)"), marsh("Maren Kay Orrin", readBy("Petra Jo Lund")), proven("w", High)},
		{"abbreviated reader", observed("Maren Kay Orrin - Marsh Lanterns (read by Wm. Lund)"), marsh("Maren Kay Orrin", readBy("William Lund")), proven("w", High)},
	})
}

func TestNumberedTitles(t *testing.T) {
	ledger := []entry{
		volume("w1", "The Heron Ledger, Vol. 1", "Edda Vane"), volume("w2", "The Heron Ledger, Vol. 2", "Edda Vane"),
		volume("p1", "Salt Winter: Part One", "Edda Vane"), volume("p2", "Salt Winter: Part Two", "Edda Vane"),
	}
	plain := []entry{volume("w", "The Heron Ledger", "Edda Vane")}

	runForms(t, []formCase{
		{"volume in words", observed("Edda Vane - The Heron Ledger, Volume Two"), ledger, proven("w2", High)},
		{"roman volume", observed("Edda Vane - The Heron Ledger - Volume II"), ledger, proven("w2", High)},
		{"volume in brackets", observed("Edda Vane - The Heron Ledger (Volume 1)"), ledger, proven("w1", High)},
		{"part in digits", observed("Edda Vane - Salt Winter Part 2"), ledger, proven("p2", High)},
		{"short part, roman", observed("Edda Vane - Salt Winter, Pt. I"), ledger, proven("p1", High)},
		{"numbered title field", fields("Salt Winter, Part II", "Vane, Edda"), ledger, proven("p2", High)},
		{"a title that ends in a mark", observed("Ola Brandt - The Band 2"), []entry{volume("w", "The Band", "Ola Brandt", placed("The Band", "2"))}, proven("w", High)},
		{"one volume marked as first", observed("Edda Vane - The Heron Ledger, Volume 1"), plain, proven("w", High)},
		{"position known to the catalogue", observed("Edda Vane - The Heron Ledger, Volume II"),
			[]entry{volume("w", "The Heron Ledger", "Edda Vane", placed("", "2"))}, proven("w", High)},
		// Misleading.
		{"no number", observed("Edda Vane - The Heron Ledger"), ledger, refused("*")},
		{"unknown volume", observed("Edda Vane - The Heron Ledger, Volume 3"), ledger, refused("*")},
		{"unknown part", observed("Edda Vane - Salt Winter, Part 3"), ledger, refused("*")},
		{"volume is not part", observed("Edda Vane - Salt Winter, Volume 2"), ledger, refused("*")},
		{"both volumes", observed("Edda Vane - The Heron Ledger, Volumes 1-2"), ledger, refused("*")},
		{"second volume of an unnumbered title", observed("Edda Vane - The Heron Ledger, Volume 2"), plain, refused(ReasonVolumeConflict)},
		{"second volume in a field", fields("The Heron Ledger, Vol. II", "Edda Vane"), plain, refused(ReasonVolumeConflict)},
		{"second part of an unnumbered title", observed("Edda Vane - The Heron Ledger, Part 2"), plain, refused("*")},
	})
}

func TestAlternateTitles(t *testing.T) {
	either := volume("w", "The Heron Ledger; or, A Clerk's Winter", "Edda Vane", readBy("Petra Lund"))
	parallel := volume("w", "Das Reiherbuch = The Heron Ledger", "Edda Vane")
	aliased := volume("w", "The Heron Ledger", "Edda Vane", alias("A Clerk's Winter"))

	runForms(t, []formCase{
		{"both titles", observed("Edda Vane - The Heron Ledger, or A Clerk's Winter"), []entry{either}, proven("w", High)},
		{"first title", observed("Edda Vane - The Heron Ledger"), []entry{either}, proven("w", Medium)},
		{"second title", observed("Edda Vane - A Clerk's Winter"), []entry{either}, proven("w", Medium)},
		{"first title field", fields("The Heron Ledger", "Vane, Edda"), []entry{either}, proven("w", Medium)},
		{"parallel title", observed("Edda Vane - The Heron Ledger"), []entry{parallel}, proven("w", Medium)},
		{"two aliases joined", observed("Edda Vane - The Heron Ledger; or, A Clerk's Winter"), []entry{aliased}, proven("w", High)},
		{"two aliases in parallel", observed("Edda Vane - The Heron Ledger = A Clerk's Winter"), []entry{aliased}, proven("w", High)},
		{"alias in brackets", observed("Edda Vane - The Heron Ledger (A Clerk's Winter)"), []entry{aliased}, proven("w", High)},
		{"aliases in folder and file", func() input {
			in := observed("Edda Vane - The Heron Ledger")
			in.Files = audio("The Heron Ledger/A Clerk's Winter - 01.mp3", "The Heron Ledger/A Clerk's Winter - 02.mp3")
			return in
		}(), []entry{aliased}, proven("w", High)},
		{"alternate of two rows", observed("Edda Vane - A Clerk's Winter"),
			[]entry{either, volume("w", "The Heron Ledger", "Edda Vane")}, proven("w", Medium)},
		// Misleading.
		{"short first title", observed("Edda Vane - Salt"), []entry{volume("w", "Salt; or, The Long Winter", "Edda Vane")}, refused(ReasonTitleUnproved)},
		{"no separator", observed("Edda Vane - Sink the Ferry"), []entry{volume("w", "Sink the Ferry or Swim Home", "Edda Vane")}, refused("*")},
		{"other second title", observed("Edda Vane - The Heron Ledger; or, The Drowned Bell"), []entry{either}, refused("*")},
		{"other second title beside aliases", observed("Edda Vane - The Heron Ledger; or, The Drowned Bell"), []entry{aliased}, refused("*")},
		{"other author", observed("Colm Dray - The Heron Ledger"), []entry{either}, refused("*")},
		{"no author", observed("The Heron Ledger"), []entry{either}, refused("*")},
		{"the title has its own work", observed("Edda Vane - The Heron Ledger"),
			[]entry{either, volume("w2", "The Heron Ledger", "Edda Vane")}, proven("w2", High)},
		{"two works share the first title", observed("Edda Vane - The Heron Ledger"),
			[]entry{either, volume("w2", "The Heron Ledger; or, The Drowned Bell", "Edda Vane")}, refused("*")},
		{"abridged text", observed("Edda Vane - The Heron Ledger (Abridged)"), []entry{either}, refused("*")},
		{"dramatised", observed("Edda Vane - The Heron Ledger (Dramatized)"), []entry{either}, refused("*")},
		{"translation", observed("Edda Vane - The Heron Ledger [French]"), []entry{either}, refused("*")},
		{"unknown bracket", observed("Edda Vane - The Heron Ledger (Retold)"), []entry{either}, refused("*")},
		{"companion", observed("Edda Vane - The Heron Ledger (Companion)"), []entry{either}, refused("*")},
		{"two works in one book", observed("Edda Vane - The Heron Ledger and Salt Winter"), []entry{either}, refused("*")},
	})
}

func TestSubtitles(t *testing.T) {
	const lund = " (read by Petra Lund)"

	long := volume("w", "The Heron Ledger: A History of Salt", "Edda Vane", readBy("Petra Lund"))
	short := volume("w", "The Heron Ledger", "Edda Vane", readBy("Petra Lund"))
	with := func(edits ...func(*entry)) []entry {
		e := long
		for _, edit := range edits {
			edit(&e)
		}

		return []entry{e}
	}
	titled := func(title string) []entry { return []entry{volume("w", title, "Edda Vane", readBy("Petra Lund"))} }
	found := want{"w", "e-w", Medium, ""}

	runForms(t, []formCase{
		{"complete title", observed("Edda Vane - The Heron Ledger: A History of Salt"), with(), proven("w", High)},
		{"first part and reader", observed("Edda Vane - The Heron Ledger" + lund), with(), found},
		{"first part and reader in fields", fields("The Heron Ledger", "Vane, Edda", func(i *input) { i.Narrator = "Lund, Petra" }), with(), found},
		{"first part and position", observed("Edda Vane - Salt Cycle 1 - The Heron Ledger"), with(placed("Salt Cycle", "1")), proven("w", Medium)},
		{"first part of an alias", observed("Edda Vane - Reiher am Wasser" + lund), with(alias("Reiher am Wasser: Eine Geschichte des Salzes")), found},
		{"short describing subtitle", observed("Edda Vane - The Heron Ledger" + lund), titled("The Heron Ledger: A Memoir"), found},
		{"observed subtitle and reader", observed("Edda Vane - The Heron Ledger: A History of Salt" + lund), []entry{short}, found},
		{"observed subtitle in a field", fields("The Heron Ledger: A History of Salt", "Edda Vane", func(i *input) { i.Narrator = "Petra Lund" }), []entry{short}, found},
		{"homonym of another author", observed("Edda Vane - The Heron Ledger" + lund),
			append(with(), volume("w2", "The Heron Ledger: Birds of the Coast", "Colm Dray")), found},

		// The first part alone proves nothing.
		{"first part only", observed("Edda Vane - The Heron Ledger"), with(), refused(ReasonTitlePartial)},
		{"first part only, in fields", fields("The Heron Ledger", "Edda Vane"), with(), refused(ReasonTitlePartial)},
		{"observed subtitle only", observed("Edda Vane - The Heron Ledger: A History of Salt"), []entry{short}, refused("*")},
		{"another reader", observed("Edda Vane - The Heron Ledger (read by Ines Voss)"), with(), refused(ReasonTitlePartial)},
		{"reader without author", observed("The Heron Ledger" + lund), with(), refused("*")},
		{"initials of the author", observed("E. Vane - The Heron Ledger" + lund), with(), refused("*")},
		{"short first part", observed("Edda Vane - Salt" + lund), titled("Salt: A History of Trade"), refused(ReasonTitlePartial)},
		{"one content word", observed("Edda Vane - On the Salt" + lund), titled("On the Salt: A History of Trade"), refused(ReasonTitlePartial)},
		{"short observed title", observed("Edda Vane - Salt: A History of Trade" + lund), titled("Salt"), refused("*")},

		// Other subtitles and competing works.
		{"another subtitle", observed("Edda Vane - The Heron Ledger: Birds of the Coast" + lund), with(), refused("*")},
		{"another subtitle beside a plain row", observed("Edda Vane - The Heron Ledger: Birds of the Coast" + lund), append(with(), short), refused("*")},
		{"no signpost", observed("Edda Vane - The Heron Ledger - A History of Salt" + lund), []entry{short}, refused(ReasonTitleConflict)},
		{"two works share the first part", observed("Edda Vane - The Heron Ledger" + lund),
			append(with(), volume("w2", "The Heron Ledger: Birds of the Coast", "Edda Vane")), refused(ReasonTitlePartial)},
		{"a longer work of the author", observed("Edda Vane - The Heron Ledger" + lund),
			append(with(), volume("w2", "Return to the Heron Ledger", "E. Vane")), refused(ReasonTitlePartial)},
		{"the plain title is another work", observed("Edda Vane - The Heron Ledger" + lund),
			append(with(), volume("w2", "The Heron Ledger", "Edda Vane", readBy("Ines Voss"))), want{"w2", "", High, ReasonEditionConflict}},
		{"the subtitle is another work", observed("Edda Vane - The Heron Ledger: Birds of the Coast" + lund),
			[]entry{short, volume("w2", "Birds of the Coast", "Edda Vane")}, refused("*")},
		{"first part is the series", observed("Edda Vane - The Salt Cycle" + lund),
			[]entry{volume("w", "The Salt Cycle: Ferry", "Edda Vane", placed("Salt Cycle", "1"), readBy("Petra Lund"))}, refused("*")},
		{"first part of a numbered book", observed("Edda Vane - The Heron Ledger" + lund), with(placed("", "3")), refused(ReasonTitlePartial)},

		// Qualifiers on either side.
		{"abridged", observed("Edda Vane - The Heron Ledger (Abridged)" + lund), with(), refused(ReasonTitlePartial)},
		{"abridged field", fields("The Heron Ledger", "Edda Vane", func(i *input) { i.Narrator, i.Abridgement = "Petra Lund", "abridged" }), with(), refused(ReasonTitlePartial)},
		{"version field", fields("The Heron Ledger", "Edda Vane", func(i *input) { i.Narrator, i.Version = "Petra Lund", "Retold for children" }), with(), refused(ReasonTitlePartial)},
		{"dramatised", observed("Edda Vane - The Heron Ledger (Full Cast)" + lund), with(), refused(ReasonTitlePartial)},
		{"translation", observed("Edda Vane - The Heron Ledger [French]" + lund), with(), refused(ReasonTitlePartial)},
		{"unknown bracket", observed("Edda Vane - The Heron Ledger (Revisited)" + lund), with(), refused(ReasonTitlePartial)},
		{"cut-off name", observed("Edda Vane - The Heron Ledger..."), with(), refused("*")},
		{"abridged subtitle", observed("Edda Vane - The Heron Ledger: The Short Text Abridged" + lund), []entry{short}, refused("*")},

		// Identifiers stay strict. One that names the work needs no reader.
		{"identifier and first part", observed("Edda Vane - The Heron Ledger", "asin", "B0QXZ7GGGG"), with(func(e *entry) { e.IDs = ids("asin", "B0QXZ7GGGG") }), want{"w", "e-w", High, ""}},
		{"identifier and another title", observed("Edda Vane - The Drowned Bell", "asin", "B0QXZ7GGGG"), with(func(e *entry) { e.IDs = ids("asin", "B0QXZ7GGGG") }), refused(ReasonIDConflict)},
		{"two identifiers of the work", observed("Edda Vane - The Heron Ledger", "asin", "B0QXZ7GGGG", "isbn", "9781234567897"), func() []entry {
			second := with(func(e *entry) { e.EditionID, e.IDs = "e-2", ids("isbn", "9781234567897") })
			return append(with(func(e *entry) { e.IDs = ids("asin", "B0QXZ7GGGG") }), second...)
		}(), want{"w", "", High, ReasonEditionConflict}},
		{"identifier of another work", observed("Edda Vane - The Heron Ledger"+lund, "asin", "B0QXZ3CCCC"), append(with(), catalogue()...), refused(ReasonIDConflict)},
		{"print number of another work", observed("Edda Vane - The Heron Ledger"+lund, "isbn", "9780306406157"), append(with(), catalogue()[7]), refused("*")},
		{"two works in files", func() input {
			in := observed("Edda Vane - The Heron Ledger" + lund)
			in.Files = audio("The Heron Ledger/01.mp3", "Cinder Court/01.mp3")
			return in
		}(), with(), refused("*")},
	})
}

// A qualifier after the colon names another text, whoever reads it.
func TestEssentialSubtitles(t *testing.T) {
	for _, sub := range []string{
		"A Companion", "The Graphic Novel", "Stories", "Selected Readings", "An Anthology", "A Radio Play", "Retold for Children",
		"A New Translation", "The Sequel", "Part Two", "Volume 2", "Book Three", "An Abridgement", "The Screenplay", "Essays",
		"Collected Letters", "A Stage Adaptation", "Study Notes", "The Second Winter", "Teacher's Guide",
		"Cinders", "The Drowned Bell",
	} {
		t.Run(sub, func(t *testing.T) {
			reader := " (read by Petra Lund)"
			full := []entry{volume("w", "The Heron Ledger: "+sub, "Edda Vane", readBy("Petra Lund"))}
			plain := []entry{volume("w", "The Heron Ledger", "Edda Vane", readBy("Petra Lund"))}

			checkShuffled(t, observed("Edda Vane - The Heron Ledger"+reader), full, refused("*"))
			checkShuffled(t, observed("Edda Vane - The Heron Ledger: "+sub+reader), plain, refused("*"))
		})
	}
}

// A partial title may help to name a work, never an edition.
func TestTitleFormsProveNoEdition(t *testing.T) {
	either := volume("w", "The Heron Ledger; or, A Clerk's Winter", "Vane, Edda, 1861-1932", readBy("Petra Lund"))
	second := either
	second.EditionID, second.Narrator = "e-2", "Ines Voss"

	for _, name := range []string{"Edda Vane - The Heron Ledger", "Edda Vane - A Clerk's Winter"} {
		for _, entries := range [][]entry{{either}, {either, second}} {
			checkShuffled(t, observed(name), entries, proven("w", Medium))
		}

		got := Map(observed(name), []entry{either, second})
		if slices.ContainsFunc(got.Evidence, func(s string) bool { return strings.HasPrefix(s, "edition:") }) {
			t.Errorf("%s: %+v", name, got)
		}

		checkShuffled(t, observed(name+" (read by Ines Voss)"), []entry{either, second}, want{"w", "e-2", Medium, ""})
		checkShuffled(t, observed(name+" (read by Somebody Else)"), []entry{either, second}, want{"w", "", Medium, ReasonEditionConflict})
	}
}
