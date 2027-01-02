//go:build cataloglab

package spoken

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// All authors, titles, readers, publishers and identifiers are invented.

type (
	entry = cataloglab.Entry
	input = cataloglab.Input
	id    = cataloglab.ID
)

func ids(kv ...string) []id {
	var out []id
	for i := 0; i < len(kv); i += 2 {
		out = append(out, id{Kind: kv[i], Value: kv[i+1]})
	}

	return out
}

func audio(paths ...string) []cataloglab.File {
	var out []cataloglab.File
	for _, p := range paths {
		out = append(out, cataloglab.File{Path: p, Size: 40 << 20})
	}

	return out
}

func catalogue() []entry {
	ashfall := entry{
		Category: Category, WorkID: "w-ashfall", CreatorID: "c-orrin", Title: "Ashfall", Creator: "Maren K. Orrin",
		Series: "The Ember Saga", Volume: "1", Language: "en", Abridgement: "unabridged",
	}
	a1, a2, a3, a4 := ashfall, ashfall, ashfall, ashfall
	a1.EditionID, a1.Narrator, a1.Publisher, a1.Date, a1.Duration = "e-ash-pell", "Tobias Pell", "Lanternroom Audio", "2014-03-11", 41000
	a1.IDs = ids("asin", "B0QXZ1AAAA", "isbn", "9781234567897")
	a2.EditionID, a2.Narrator, a2.Publisher, a2.Date, a2.Duration = "e-ash-voss", "Ines Voss", "Quillwave", "2019-09-02", 43800
	a2.IDs = ids("asin", "B0QXZ2BBBB")
	a3.EditionID, a3.Narrator, a3.Abridgement, a3.Duration, a3.Date = "e-ash-pell-abr", "Tobias Pell", "abridged", 19000, "2009"
	a4.EditionID, a4.Narrator, a4.Language, a4.Title = "e-ash-de", "Jorn Halde", "de", "Aschefall"

	rising := entry{
		Category: Category, WorkID: "w-rising", CreatorID: "c-orrin", EditionID: "e-rising", Title: "Ashfall Rising",
		Creator: "Maren K. Orrin", Series: "The Ember Saga", Volume: "2", Narrator: "Tobias Pell",
		Language: "en", Abridgement: "unabridged", IDs: ids("asin", "B0QXZ3CCCC"),
	}
	homonym := entry{
		Category: Category, WorkID: "w-ashfall-other", CreatorID: "c-dray", EditionID: "e-other", Title: "Ashfall",
		Creator: "Colm Dray", Narrator: "Petra Lund", Language: "en",
	}
	solo := entry{
		Category: Category, WorkID: "w-glass", CreatorID: "c-dray", EditionID: "e-glass", Title: "The Glass Orchard",
		Creator: "Colm Dray", Narrator: "Petra Lund", Language: "en", Abridgement: "unabridged",
		Publisher: "Quillwave", Date: "2016-05-01", Duration: 30000,
	}
	print := entry{
		Category: "ebook", WorkID: "w-glass", EditionID: "e-glass-epub", Title: "The Glass Orchard",
		Creator: "Colm Dray", Format: "epub", IDs: ids("isbn", "9780306406157"),
	}

	return []entry{a1, a2, a3, a4, rising, homonym, solo, print}
}

type want struct{ work, edition, confidence, reason string }

func check(t *testing.T, in input, entries []entry, w want) {
	t.Helper()

	got := Map(in, entries)
	if got.Category != Category || got.WorkID != w.work || got.EditionID != w.edition ||
		(w.confidence != "" && got.Confidence != w.confidence) || (w.reason != "*" && got.Reason != w.reason) {
		t.Errorf("%s: got %+v, want %+v", in.Name, got, w)
	}

	if got.WorkID == "" && got.EditionID == "" &&
		(got.Confidence != None || got.Reason == "" || got.CreatorID != "" || len(got.Evidence) > 0) {
		t.Errorf("%s: malformed abstention %+v", in.Name, got)
	}

	if (got.WorkID != "") && got.Reason == "" && got.EditionID == "" {
		t.Errorf("%s: unresolved edition needs a reason: %+v", in.Name, got)
	}
}

func TestReleaseNames(t *testing.T) {
	for name, w := range map[string]want{
		// Work with a proven reader.
		"Maren K. Orrin - Ashfall (read by Ines Voss) [Unabridged]":                  {"w-ashfall", "e-ash-voss", High, ""},
		"Maren.K.Orrin.-.Ashfall.Read.by.Ines.Voss.Unabridged.MP3-GRPX":              {"w-ashfall", "e-ash-voss", High, ""},
		"Ashfall by Maren Orrin, narrated by Ines Voss (Unabridged) [M4B 64kbps]":    {"w-ashfall", "e-ash-voss", Medium, ""},
		"Orrin, Maren K. - [Ember Saga 01] - Ashfall {Ines Voss}":                    {"w-ashfall", "e-ash-voss", Medium, ""},
		"Maren_K_Orrin-Ashfall-AUDIOBOOK-MP3-2019-GRPX":                              {"w-ashfall", "", High, ReasonEditionUnproved},
		"Maren K. Orrin - The Ember Saga, Book 1 - Ashfall (read by Tobias Pell)":    {"w-ashfall", "", High, ReasonEditionAmbiguous},
		"Maren K. Orrin - Ashfall (Tobias Pell) [Unabridged]":                        {"w-ashfall", "e-ash-pell", High, ""},
		"Maren K. Orrin - Ashfall (Tobias Pell) [Abridged]":                          {"w-ashfall", "e-ash-pell-abr", High, ""},
		"Maren K. Orrin - Ashfall [German] [Jorn Halde]":                             {"w-ashfall", "e-ash-de", High, ""},
		"Maren K. Orrin - Aschefall (Ungekürzt) gelesen von Jorn Halde":              {"w-ashfall", "e-ash-de", High, ""},
		"The Glass Orchard - Colm Dray - Petra Lund - 2016 - Quillwave [B0QXZ9ZZZZ]": {"w-glass", "e-glass", High, ""},
		// The only edition on file is not evidence for it.
		"Colm Dray - The Glass Orchard (Unabridged) [English] [Audiobook]": {"w-glass", "", High, ReasonEditionUnproved},
		"Colm Dray - Glass Orchard, The [MP3]":                             {"w-glass", "", High, ReasonEditionUnproved},
		"Colm Dray - The Glass Orchard (read by Somebody Else)":            {"w-glass", "", High, ReasonEditionConflict},
		"Colm Dray - The Glass Orchard (1998) (read by Petra Lund)":        {"w-glass", "e-glass", Medium, ""},
		"Colm Dray - The Glass Orchard (2022) (read by Petra Lund)":        {"w-glass", "", High, ReasonEditionConflict},
		"Colm Dray - The Glass Orchard [French] (read by Petra Lund)":      {"w-glass", "", High, ReasonEditionConflict},
		"Colm Dray - The Glass Orchard (Part 1 of 3) (read by Petra Lund)": {"w-glass", "", High, ReasonEditionPartial},
		"Colm Dray - The Glass Orchard 8h 20m [Quillwave]":                 {"w-glass", "e-glass", High, ""},
		"Colm Dray - The Glass Orchard 8h 20m":                             {"w-glass", "", High, ReasonEditionUnproved},
		// Homonyms and decoys.
		"Colm Dray - Ashfall":                                      {"w-ashfall-other", "", High, ReasonEditionUnproved},
		"Maren K. Orrin - Ashfall Rising":                          {"w-rising", "", High, ReasonEditionUnproved},
		"Maren K. Orrin - Ashfall - Ashfall Rising":                {"", "", None, ReasonTitleConflict},
		"Maren K. Orrin - Ashfall 2":                               {"", "", None, ReasonTitleUnproved},
		"Maren K. Orrin - Ashfall [Ashfall Rising]":                {"", "", None, ReasonAmbiguousWork},
		"Maren K. Orrin - Ashfall (Cinder Court)":                  {"w-ashfall", "", Medium, ReasonEditionUnproved},
		"Maren K. Orrin - Ashfall (Book 1)-Rising":                 {"", "", None, ReasonTitleConflict},
		"Maren K. Orrin - Ashfall read by Pell":                    {"w-ashfall", "", High, ReasonEditionUnproved},
		"Maren K. Orrin - Ashfall read by Petra Lund":              {"w-ashfall", "", High, ReasonEditionConflict},
		"Maren K. Orrin - Ashfall [epub]":                          {"", "", None, ReasonNotAudio},
		"Maren K. Orrin - Ashfall Falling":                         {"", "", None, ReasonTitleUnproved},
		"Maren K. Orrin - Ashfall - Cinder Court":                  {"", "", None, ReasonTitleConflict},
		"Maren K. Orrin - Ember Saga Book 2 - Ashfall":             {"", "", None, ReasonVolumeConflict},
		"Maren K. Orrin - Ember Saga Book Two - Ashfall Rising":    {"w-rising", "", High, ReasonEditionUnproved},
		"Maren K. Orrin - Salt Cycle Book 1 - Ashfall":             {"", "", None, ReasonSeriesConflict},
		"Maren J. Orrin - Ashfall":                                 {"", "", None, ReasonAuthorUnproved},
		"Ashfall":                                                  {"", "", None, ReasonAuthorUnproved},
		"M. Orrin - Ashfall":                                       {"", "", None, ReasonAuthorUnproved},
		"Ashfall - read by Ines Voss":                              {"w-ashfall", "e-ash-voss", Medium, ""},
		"The Ember Saga 01 - Ashfall":                              {"w-ashfall", "", Medium, ReasonEditionUnproved},
		"Stranger Person - Ashfall - read by Ines Voss":            {"", "", None, ReasonAuthorUnproved},
		"Maren K. Orrin - Ashfa...":                                {"", "", None, "*"},
		"Maren K. Orrin - Ashfall...":                              {"", "", None, ReasonTruncated},
		"Maren K. Orrin - Ashfall & Ashfall Rising":                {"", "", None, "*"},
		"Maren K. Orrin - Ember Saga Books 1-2":                    {"", "", None, "*"},
		"Maren K. Orrin - Ashfall (Ember Saga Books 1-2)":          {"", "", None, ReasonMultiple},
		"Maren K. Orrin - Ashfall (Complete Series)":               {"", "", None, ReasonMultiple},
		"Maren K. Orrin - Ashfall (Original Soundtrack)":           {"", "", None, ReasonMusic},
		"Maren K. Orrin - Ashfall (Podcast)":                       {"", "", None, ReasonPodcast},
		"Maren K. Orrin - Ashfall (Lecture Course)":                {"", "", None, ReasonCourse},
		"Summary of Ashfall - Maren K. Orrin":                      {"", "", None, "*"},
		"Maren K. Orrin - Ashfall (Study Guide)":                   {"", "", None, ReasonDerivative},
		"Maren K. Orrin - Ashfall (Book 1, 64 kbps) (Ines Voss)":   {"w-ashfall", "e-ash-voss", "", ""},
		"Maren K. Orrin - Ashfall (Full Cast) (read by Ines Voss)": {"w-ashfall", "", "", "*"},
	} {
		check(t, input{Name: name, Category: Category, Complete: true}, catalogue(), w)
	}
}

func TestFileLayouts(t *testing.T) {
	const orrin = "Maren K. Orrin"

	for _, c := range []struct {
		label string
		name  string
		files []string
		want  want
	}{
		{"chapters", orrin + " - Ashfall", []string{"01 - A Cold Arrival.mp3", "02 - The Kiln.mp3", "03 - Epilogue.mp3"}, want{"w-ashfall", "", High, ReasonEditionUnproved}},
		{"chapter named like a homonym", "Colm Dray - The Glass Orchard", []string{"01 - Rain.mp3", "02 - Ashfall Rising.mp3"}, want{"w-glass", "", High, ReasonEditionUnproved}},
		{"chapters inside book parts", orrin + " - Ashfall", []string{"Book 1 - Chapter 01.mp3", "Book 2 - Chapter 02.mp3"}, want{"w-ashfall", "", High, ReasonEditionUnproved}},
		{"discs", "audiobook", []string{orrin + "/Ashfall (Ines Voss)/CD 1/01.mp3", orrin + "/Ashfall (Ines Voss)/CD 2/01.mp3"}, want{"w-ashfall", "e-ash-voss", "", ""}},
		{"series folders", orrin, []string{"Ember Saga/02 - Ashfall Rising/Chapter 01.m4b", "Ember Saga/02 - Ashfall Rising/Chapter 02.m4b"}, want{"w-rising", "", High, ReasonEditionUnproved}},
		{"series named like its first book", orrin + " - Ashfall", []string{"01 - Ashfall.m4b", "02 - Ashfall Rising.m4b"}, want{"", "", None, ReasonMultiple}},
		{"pack with an unknown book", orrin + " - Ashfall", []string{"Ashfall/01.mp3", "Cinder Court/01.mp3"}, want{"", "", None, ReasonMultiple}},
		{"pack of files with an unknown book", orrin + " - Ashfall", []string{orrin + " - Ashfall.mp3", orrin + " - Cinder Court.mp3"}, want{"", "", None, ReasonMultiple}},
		{"pack of book containers", orrin + " - Ashfall", []string{"Cinder Court.m4b", "Salt Lantern.m4b"}, want{"", "", None, ReasonMultiple}},
		{"author folder with two works", orrin, []string{"Ashfall/01.mp3", "Ashfall Rising/01.mp3"}, want{"", "", None, ReasonMultiple}},
		{"single file contradicts name", orrin + " - Ashfall", []string{"Cinder Court.m4b"}, want{"", "", None, ReasonTitleConflict}},
		{"single file names the sequel", orrin + " - Ashfall", []string{orrin + " - Ashfall Rising.m4b"}, want{"", "", None, "*"}},
		{"file supplies the author", "Ashfall [Unabridged]", []string{orrin + " - Ashfall - 01.mp3", orrin + " - Ashfall - 02.mp3"}, want{"w-ashfall", "", High, ReasonEditionUnproved}},
		{"opaque upload name", "x7f3k99q", []string{orrin + " - Ashfall.m4b", "cover.jpg"}, want{"", "", None, "unsupported_file"}},
		{"other name", "Winter Atlas", []string{orrin + " - Ashfall.m4b"}, want{"", "", None, "*"}},
		{"companion ebook", orrin + " - Ashfall", []string{"Ashfall.m4b", "Ashfall 9781234567897.epub"}, want{"", "", None, "unsupported_file"}},
		{"ebook only", orrin + " - Ashfall", []string{"Ashfall 9781234567897.epub"}, want{"", "", None, ReasonNotAudio}},
		{"film", orrin + " - Ashfall", []string{"Ashfall.mkv"}, want{"", "", None, ReasonVideo}},
		{"podcast", orrin + " - Ashfall", []string{"Episode 1 - Rain.mp3", "Episode 2 - Snow.mp3"}, want{"", "", None, ReasonPodcast}},
		{"course", orrin + " - Ashfall", []string{"Lecture 01 - Rain.mp3", "Lecture 02 - Snow.mp3"}, want{"", "", None, ReasonCourse}},
		{"bare book folders", orrin + " - Ashfall", []string{"Book 1/01.mp3", "Book 2/01.mp3"}, want{"", "", None, ReasonMultiple}},
		{"lone numbered sequel", orrin + " - Ashfall", []string{"Ashfall 2.m4b"}, want{"", "", None, ReasonTitleConflict}},
		{"name and folder name two readers", orrin + " - Ashfall [Ines Voss]", []string{orrin + " - Ashfall [Tobias Pell]/01.mp3"}, want{"w-ashfall", "", High, ReasonEditionUnproved}},
		{"windows separators", "audiobook", []string{orrin + `\Ashfall\01.mp3`}, want{"w-ashfall", "", High, ReasonEditionUnproved}},
	} {
		t.Run(c.label, func(t *testing.T) {
			check(t, input{Name: c.name, Category: Category, Complete: true, Files: audio(c.files...)}, catalogue(), c.want)
		})
	}
}

func TestStructuredFields(t *testing.T) {
	base := input{Name: "upload", Category: Category, Complete: true, Title: "Ashfall", Creator: "Orrin, Maren K."}

	for label, c := range map[string]struct {
		edit func(*input)
		want want
	}{
		"work only":            {func(*input) {}, want{"w-ashfall", "", High, ReasonEditionUnproved}},
		"reader":               {func(i *input) { i.Narrator = "Voss, Ines" }, want{"w-ashfall", "e-ash-voss", Medium, ""}},
		"reader with surname":  {func(i *input) { i.Narrator = "Voss" }, want{"w-ashfall", "", High, ReasonEditionUnproved}},
		"duration, publisher":  {func(i *input) { i.Duration, i.Publisher = 43750, "Quillwave Publishing" }, want{"w-ashfall", "e-ash-voss", High, ""}},
		"duration contradicts": {func(i *input) { i.Duration, i.Narrator = 20000, "Ines Voss" }, want{"w-ashfall", "", High, ReasonEditionConflict}},
		"date contradicts":     {func(i *input) { i.Date, i.Narrator = "2021", "Ines Voss" }, want{"w-ashfall", "", High, ReasonEditionConflict}},
		"publisher contradicts": {func(i *input) { i.Publisher, i.Narrator = "Lanternroom Audio", "Ines Voss" },
			want{"w-ashfall", "", High, ReasonEditionConflict}},
		"language contradicts": {func(i *input) { i.Language, i.Narrator = "fr", "Ines Voss" }, want{"w-ashfall", "", High, ReasonEditionConflict}},
		"name and field disagree on abridgement": {func(i *input) { i.Name, i.Abridgement, i.Narrator = "[Abridged]", "unabridged", "Ines Voss" },
			want{"w-ashfall", "", High, ReasonEditionConflict}},
		"position contradicts": {func(i *input) { i.Series, i.Volume = "Ember Saga", "Book 2" }, want{"", "", None, ReasonVolumeConflict}},
		"series contradicts":   {func(i *input) { i.Series = "Salt Cycle" }, want{"", "", None, ReasonSeriesConflict}},
		"author contradicts":   {func(i *input) { i.Creator = "Someone Else" }, want{"", "", None, "*"}},
		"title contradicts":    {func(i *input) { i.Title, i.Name = "Cinder Court", "Maren K. Orrin - Ashfall" }, want{"", "", None, "*"}},
		"incomplete list":      {func(i *input) { i.Complete = false }, want{"w-ashfall", "", Medium, ReasonEditionUnproved}},
		"truncated inside a longer title": {func(i *input) { i.Truncated, i.Complete = true, false },
			want{"", "", None, ReasonTruncated}},
		"truncated with audio id": {func(i *input) { i.Truncated, i.IDs = true, ids("asin", "b0qxz2bbbb") },
			want{"w-ashfall", "e-ash-voss", Medium, ""}},
		"music category": {func(i *input) { i.Category = "music" }, want{"", "", None, ReasonCategory}},
	} {
		t.Run(label, func(t *testing.T) {
			in := base
			c.edit(&in)
			check(t, in, catalogue(), c.want)
		})
	}

	truncated := input{Name: "Colm Dray - The Glass Orchard (read by Petra Lund)", Category: Category, Truncated: true}
	check(t, truncated, catalogue(), want{"w-glass", "", Medium, ReasonEditionPartial})
}

func TestIdentifiers(t *testing.T) {
	in := func(name string, kv ...string) input {
		return input{Name: name, Category: Category, Complete: true, IDs: ids(kv...)}
	}

	for _, c := range []struct {
		in   input
		want want
	}{
		{in("B0QXZ2BBBB"), want{"w-ashfall", "e-ash-voss", High, ""}},
		{in("Maren K. Orrin - Ashfall [B0QXZ2BBBB]"), want{"w-ashfall", "e-ash-voss", High, ""}},
		{in("Maren K. Orrin - Ashfall", "isbn", "978-1-234-56789-7"), want{"w-ashfall", "e-ash-pell", High, ""}},
		{in("Maren K. Orrin - Ashfall", "isbn", "123456789X"), want{"w-ashfall", "e-ash-pell", High, ""}},
		{in("Maren K. Orrin - Ashfall", "isbn", "9780000000002"), want{"w-ashfall", "", High, ReasonEditionUnproved}},
		{in("Maren K. Orrin - Ashfall", "isbn", "978-1-234-56789-0"), want{"w-ashfall", "", High, ReasonEditionUnproved}},
		// An ISBN that an ebook entry carries proves neither audio nor edition.
		{in("upload", "isbn", "9780306406157"), want{"", "", None, ReasonTitleUnproved}},
		{in("Colm Dray - The Glass Orchard", "isbn", "0306406152"), want{"w-glass", "", High, ReasonEditionUnproved}},
		// Contradictions.
		{in("Maren K. Orrin - Ashfall", "asin", "B0QXZ3CCCC"), want{"", "", None, "*"}},
		{in("Maren K. Orrin - Cinder Court", "asin", "B0QXZ2BBBB"), want{"", "", None, ReasonIDConflict}},
		{in("upload", "asin", "B0QXZ2BBBB", "asin", "B0QXZ3CCCC"), want{"", "", None, ReasonMultiple}},
		{in("Maren K. Orrin - Ashfall", "asin", "B0QXZ2BBBB", "asin", "B0QXZ1AAAA"), want{"w-ashfall", "", High, ReasonEditionConflict}},
		{in("Maren K. Orrin - Ashfall (read by Tobias Pell)", "asin", "B0QXZ2BBBB"), want{"w-ashfall", "", High, ReasonEditionConflict}},
	} {
		check(t, c.in, catalogue(), c.want)
	}

	ol := catalogue()
	ol[6].IDs = ids("ol_work", "/works/OL900W")
	check(t, in("Colm Dray - The Glass Orchard", "ol_work", "OL901W"), ol, want{"", "", None, ReasonIDConflict})
	check(t, in("upload", "ol_work", "OL900W"), ol, want{"w-glass", "", High, ReasonEditionUnproved})

	// The same number on a readable edition disqualifies it for audio.
	shared := append(catalogue(), entry{Category: "ebook", WorkID: "w-ashfall", IDs: ids("isbn", "9781234567897")})
	check(t, in("Maren K. Orrin - Ashfall", "isbn", "9781234567897"), shared, want{"w-ashfall", "", High, ReasonEditionUnproved})

	text := catalogue()
	text[6].Format = "Hardcover"
	check(t, in("Colm Dray - The Glass Orchard (read by Petra Lund)"), text, want{"w-glass", "", High, ReasonEditionUnproved})
}

func TestReissuesAndUnknownReaders(t *testing.T) {
	base := catalogue()[6]
	reissue := base
	reissue.EditionID, reissue.Date, reissue.Publisher, reissue.Duration = "e-glass-2", "2021-01-01", "Tidemark", 30010
	blank := entry{Category: Category, WorkID: "w-glass", EditionID: "e-glass-3", Title: base.Title, Creator: base.Creator}

	in := input{Name: "Colm Dray - The Glass Orchard (read by Petra Lund)", Category: Category, Complete: true}
	check(t, in, []entry{base, reissue}, want{"w-glass", "", High, ReasonEditionAmbiguous})
	check(t, in, []entry{base, blank}, want{"w-glass", "", High, ReasonEditionAmbiguous})

	in.Name = "Colm Dray - The Glass Orchard (2021) (read by Petra Lund)"
	check(t, in, []entry{base, reissue, blank}, want{"w-glass", "e-glass-2", High, ""})
}

func TestTitlesAndPeople(t *testing.T) {
	book := func(title, creator, narrator string) entry {
		return entry{Category: Category, WorkID: "w", EditionID: "e", Title: title, Creator: creator, Narrator: narrator}
	}

	for _, c := range []struct {
		name string
		e    entry
		want want
	}{
		{"Ola Brandt - 1987 (2011) [Unabridged]", book("1987", "Ola Brandt", ""), want{"w", "", High, ReasonEditionUnproved}},
		{"Ola Brandt - Stand by Noon", book("Stand by Noon", "Ola Brandt", ""), want{"w", "", High, ReasonEditionUnproved}},
		{"Ola Brandt - Tidewater - A History of Salt", book("Tidewater: A History of Salt", "Ola Brandt", ""), want{"w", "", High, ReasonEditionUnproved}},
		{"Ola Brandt - Tidewater", book("Tidewater: A History of Salt", "Ola Brandt", ""), want{"", "", None, ReasonTitlePartial}},
		{"Ola Brandt - The Podcast Thief", book("The Podcast Thief", "Ola Brandt", ""), want{"w", "", High, ReasonEditionUnproved}},
		{"Ola Brandt - The Shepherd_s Étude", book("The Shepherd’s Etude", "Ola Brandt", ""), want{"w", "", High, ReasonEditionUnproved}},
		{"JRT Brandt - Salt", book("Salt", "J. R. T. Brandt", ""), want{"w", "", High, ReasonEditionUnproved}},
		{"Ola Brandt & Mina Roe - Salt", book("Salt", "Mina Roe, Ola Brandt", ""), want{"w", "", High, ReasonEditionUnproved}},
		{"Ola Brandt - Salt", book("Salt", "Ola Brandt", "Ola Brandt"), want{"w", "", High, ReasonEditionUnproved}},
		{"Ola Brandt - Salt (read by the author)", book("Salt", "Ola Brandt", "Ola Brandt"), want{"w", "e", Medium, ""}},
		{"Ola Brandt - Salt (read by Ed Fenn & Mina Roe)", book("Salt", "Ola Brandt", "Mina Roe; Ed Fenn"), want{"w", "e", Medium, ""}},
		{"Ola Brandt - Salt (read by Ed Fenn)", book("Salt", "Ola Brandt", "Mina Roe; Ed Fenn"), want{"w", "", High, ReasonEditionUnproved}},
		{"Ola Brandt", book("Ola Brandt", "Ola Brandt", ""), want{"", "", None, ReasonAuthorUnproved}},
		{"Ola Brandt - Salt Road 03 - Ferry", book("Ferry", "Ola Brandt", ""), want{"w", "", Medium, ReasonEditionUnproved}},
		{"Ола Брандт - Соль", book("Соль", "Ола Брандт", ""), want{"w", "", High, ReasonEditionUnproved}},
	} {
		check(t, input{Name: c.name, Category: Category, Complete: true}, []entry{c.e}, c.want)
	}
}

func TestVersions(t *testing.T) {
	plain := entry{
		Category: Category, WorkID: "w", EditionID: "plain", Title: "Salt", Creator: "Ola Brandt",
		Narrator: "Ed Fenn", Abridgement: "unabridged", Date: "2012",
	}
	drama := plain
	drama.EditionID, drama.Narrator, drama.Version, drama.Abridgement, drama.Date = "drama", "Full Cast", "Dramatized", "", "2018"

	in := input{Name: "Ola Brandt - Salt (Dramatized Adaptation) (Full Cast) (2018)", Category: Category, Complete: true}
	check(t, in, []entry{plain, drama}, want{"w", "drama", High, ""})

	in.Name = "Ola Brandt - Salt (Full Cast)"
	check(t, in, []entry{plain, drama}, want{"w", "", High, ReasonEditionUnproved})
}

func TestEqualWorksStayAmbiguous(t *testing.T) {
	a := entry{Category: Category, WorkID: "w1", EditionID: "e1", Title: "Salt", Creator: "Ola Brandt"}
	b := a
	b.WorkID, b.EditionID = "w2", "e2"

	in := input{Name: "Ola Brandt - Salt", Category: Category, Complete: true}
	check(t, in, []entry{a, b}, want{"", "", None, ReasonAmbiguousWork})

	a.Series, a.Volume = "Shoreline", "3"
	in.Name = "Ola Brandt - Shoreline 03 - Salt"
	check(t, in, []entry{a, b}, want{"w1", "", High, ReasonEditionUnproved})
}

func TestNoCandidates(t *testing.T) {
	in := input{Name: "Colm Dray - The Glass Orchard", Category: Category}
	check(t, in, nil, want{"", "", None, ReasonNoCandidates})
	check(t, in, catalogue()[7:], want{"", "", None, ReasonNoCandidates})
	check(t, input{}, catalogue(), want{"", "", None, ReasonNotAudio})
}

func TestOrderIndependentAndPure(t *testing.T) {
	r := rand.New(rand.NewSource(1))

	for _, in := range []input{
		{Name: "Maren K. Orrin - Ashfall (Tobias Pell)", Category: Category, Complete: true},
		{Name: "Maren K. Orrin - Ashfall (Ines Voss) [B0QXZ2BBBB]", Files: audio("a/02.mp3", "a/01.mp3"), Complete: true},
		{Name: "x", IDs: ids("asin", "B0QXZ3CCCC", "asin", "B0QXZ2BBBB"), Category: Category},
		{Name: "Nobody - Nothing", Category: Category},
	} {
		entries := catalogue()
		first := Map(in, entries)

		for range 50 {
			r.Shuffle(len(entries), func(i, j int) { entries[i], entries[j] = entries[j], entries[i] })

			inBefore, before := fmt.Sprintf("%#v", in), slices.Clone(entries)
			if got := Map(in, entries); !reflect.DeepEqual(got, first) {
				t.Fatalf("%s: %+v then %+v", in.Name, first, got)
			}

			if fmt.Sprintf("%#v", in) != inBefore || !reflect.DeepEqual(entries, before) {
				t.Fatal("arguments changed")
			}
		}
	}
}

func FuzzMap(f *testing.F) {
	f.Add("Maren K. Orrin - Ashfall (Ines Voss) [B0QXZ2BBBB]", "Ashfall", "a/01 - Ashfall.m4b")
	f.Add("((]Book 1-3 … É\xff", "...", "//.mp3")
	f.Fuzz(func(t *testing.T, name, title, path string) {
		in := input{Name: name, Title: title, Files: audio(path), Category: Category, Complete: true}
		if got := Map(in, catalogue()); (got.Confidence == None) != (got.WorkID == "") || got.Category != Category {
			t.Fatalf("%+v", got)
		}
	})
}

func BenchmarkMap(b *testing.B) {
	var (
		paths   []string
		entries []entry
	)

	for i := range 500 {
		paths = append(paths, fmt.Sprintf("Maren K. Orrin - Ashfall/%03d - Maren K. Orrin - Ashfall - Part %d.mp3", i, i))
	}

	for i := range 10 {
		for _, e := range catalogue() {
			e.WorkID = fmt.Sprint(e.WorkID, strings.Repeat("x", i))
			entries = append(entries, e)
		}
	}

	in := input{Name: "Maren K. Orrin - Ashfall", Files: audio(paths...), Category: Category, Complete: true}
	for b.Loop() {
		Map(in, entries)
	}
}

func TestDisputeVideoNameAndFormat(t *testing.T) {
	for _, spec := range []struct{ suffix, format string }{{".mkv", ""}, {".Mp4", ""}, {"", "mkv"}, {"", "video/webm"}, {".AVI ", ""}} {
		for _, withFiles := range []bool{true, false} {
			in := input{Name: "Colm Dray - Ashfall" + spec.suffix, Format: spec.format, Category: Category, Complete: true}
			if withFiles {
				in.Files = []cataloglab.File{{Path: "part01.mp3", Size: 10}}
			}
			if got := Map(in, catalogue()); got.WorkID != "" || got.Reason != ReasonVideo {
				t.Errorf("video %+v gave %+v", in, got)
			}
		}
	}
}
