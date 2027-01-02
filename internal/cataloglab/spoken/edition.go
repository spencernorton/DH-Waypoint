//go:build cataloglab

package spoken

import (
	"maps"
	"slices"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// facts are edition observations. A set with two values contradicts itself.
type facts struct {
	readers      [][]string
	sure         [][]string // the readers that no chapter title could explain
	cast         bool
	drama        bool
	languages    map[string]bool
	abridgements map[string]bool
	publishers   map[string]bool // canonical company names
	years        []string        // written in a name; may be the first publication
	date         string
	duration     int
	durations    []int // every observed one, to contradict
	version      string
	titles       map[string]bool
	partial      bool
}

// trusted returns the readings that describe the whole release. File names
// count only when nothing in them could be a chapter title.
func (v *view) trusted() []reading {
	out := []reading{v.name, v.title}

	for _, d := range v.o.folders {
		out = append(out, v.folders[d])
	}

	for _, r := range v.stems {
		if !r.chapter && r.clean() {
			out = append(out, r)
		}
	}

	return out
}

// readers returns every observed narrator. An author's name counts only when
// the text says who reads. A bare name on some of several files may be a chapter
// title: it still contradicts, but sure leaves it out.
func (v *view) readers() (out, sure [][]string) {
	add := func(n []string) { out, sure = addPhrase(out, n), addPhrase(sure, n) }

	o := v.o
	texts := append([]text{o.name, o.title}, o.stems...)

	for _, d := range o.folders {
		texts = append(texts, o.folderText[d])
	}

	for _, t := range texts {
		for _, n := range t.narrators {
			add(n)
		}

		if t.byAuthor && len(v.w.authors) == 1 {
			add(v.w.authors[0])
		}
	}

	for _, n := range people(o.in.Narrator) {
		if p := strings.Join(n, " "); !nobody[p] && !castNames[p] {
			add(n)
		}
	}

	files := map[string]int{}

	for i, r := range v.trusted() {
		seen := map[string]bool{}
		for _, p := range r.pieces {
			if p.kind != pieceNarrator {
				continue
			}

			n := strings.Fields(p.value)
			if i >= 2+len(o.folders) && !r.titled() {
				if seen[p.value] {
					continue
				}
				seen[p.value] = true
				if files[p.value]++; files[p.value] < len(v.stems) {
					out = addPhrase(out, n)
					continue
				}
			}

			add(n)
		}
	}

	return out, sure
}

func (v *view) facts() facts {
	in := v.o.in
	readers, sure := v.readers()
	f := facts{
		readers: readers, sure: sure, languages: map[string]bool{}, abridgements: map[string]bool{},
		publishers: map[string]bool{}, titles: map[string]bool{},
		date: in.Date, duration: in.Duration, version: versionOf(in.Version),
		cast:  v.o.name.cast || v.o.title.cast || castNames[phrase(in.Narrator)],
		drama: isDramatic(in.Version),
	}

	if code := languageOf(in.Language); code != "" {
		f.languages[code] = true
	}

	for _, field := range []string{in.Abridgement, in.Version} {
		if a := abridgementOf(field); a != "" {
			f.abridgements[a] = true
		}
	}

	if p := company(in.Publisher); len(p) > 0 {
		f.publishers[strings.Join(p, " ")] = true
	}

	if f.duration <= 0 {
		f.duration = max(v.o.name.duration, v.o.title.duration)
	}

	if in.Duration > 0 {
		f.durations = append(f.durations, in.Duration)
	}
	f.durations = append(f.durations, v.o.name.durations...)
	f.durations = append(f.durations, v.o.title.durations...)

	for i, r := range v.trusted() {
		for _, p := range r.pieces {
			switch p.kind {
			case pieceCast:
				f.cast = true
			case pieceDrama:
				f.drama = true
			case pieceLanguage:
				f.languages[p.value] = true
			case pieceAbridgement:
				f.abridgements[p.value] = true
			case piecePublisher:
				f.publishers[strings.Join(company(p.value), " ")] = true
			case pieceYear:
				f.years = append(f.years, p.value)
			case pieceTitle:
				f.titles[p.value] = true
			case piecePartial:
				f.partial = f.partial || i < 2
			}
		}
	}

	return f
}

// versionOf keeps what the abridgement and cast checks do not cover.
func versionOf(s string) string {
	if isDramatic(s) {
		return ""
	}

	return strings.Join(slices.DeleteFunc(words(s), func(w string) bool {
		return abridgements[w] != "" || w == "edition" || w == "version"
	}), " ")
}

// match compares the facts with one row of an edition. conflicts and foreign
// exclude it; agree lists the attributes that support it.
type match struct {
	id        string
	agree     map[string]bool
	conflicts bool // an attribute contradicts the row
	retitled  bool // the observed title is not one of the row's titles
	foreign   bool // an observed identifier belongs to another edition
	holds     bool // the row carries an observed identifier
	silent    bool // a special edition that the observations do not mention
	otherCopy bool // has another LibriVox number than an observed, unusable one
}

func (v *view) compare(f facts, e cataloglab.Entry) match {
	m := match{id: e.EditionID, agree: map[string]bool{}}
	check := func(name string, agrees, conflicts bool) {
		if agrees {
			m.agree[name] = true
		}

		m.conflicts = m.conflicts || conflicts
	}

	checkID := func(kind string, agrees, foreign bool) {
		if agrees {
			m.agree[kind] = true
		}

		m.foreign = m.foreign || foreign
	}

	m.holds = v.compareIDs(e, checkID)
	m.otherCopy = v.compareRecording(e, checkID)
	m.holds = m.holds || m.agree[librivoxKind]
	compareReaders(f, e, check)

	if len(f.sure) == 0 {
		delete(m.agree, "narrator")
		delete(m.agree, "narrator_partial")
	}

	if code := languageOf(e.Language); code != "" && len(f.languages) > 0 {
		check("language", len(f.languages) == 1 && f.languages[code], !f.languages[code] || len(f.languages) > 1)
	}

	own := abridgementOf(e.Abridgement, e.Version)
	if len(f.abridgements) > 1 {
		check("", false, true)
	} else if own != "" && len(f.abridgements) > 0 {
		check("abridgement", f.abridgements[own], !f.abridgements[own])
	}

	drama := isDramatic(e.Version, e.Title) || (isDramatic(e.Narrator) && len(people(e.Narrator)) == 1)
	m.silent = (own == "abridged" && len(f.abridgements) == 0) || (drama && !f.drama && !f.cast)
	check("version", false, f.drama && !drama && (own != "" || versionOf(e.Version) != ""))

	if ver := versionOf(e.Version); ver != "" && f.version != "" {
		check("version", ver == f.version, ver != f.version)
	}

	if own := strings.Join(company(e.Publisher), " "); own != "" && len(f.publishers) > 0 {
		related := slices.ContainsFunc(slices.Collect(maps.Keys(f.publishers)), func(p string) bool {
			return containsPhrase(p, own) || containsPhrase(own, p)
		})
		check("publisher", f.publishers[own] && len(f.publishers) == 1, !f.publishers[own] && !related)
	}

	compareDate(f, e.Date, check)

	// A partial file list cannot show a shorter recording.
	if f.duration > 0 && e.Duration > 0 && !v.o.in.Truncated {
		for _, d := range f.durations {
			diff := max(d-e.Duration, e.Duration-d)
			short := d < e.Duration && !v.o.in.Complete
			check("duration", d == f.duration && diff <= max(60, e.Duration/200), diff > max(300, e.Duration*3/100) && !short)
		}
	}

	// A translated title belongs to the entries that carry it, unless the
	// observed language says which translation it is.
	for t := range f.titles {
		if !m.agree["language"] && !slices.ContainsFunc(append([]string{e.Title}, e.TitleAliases...), func(own string) bool {
			p := strings.Join(titlePhrase(e, own), " ")
			return p == t || containsPhrase(p, t) || containsPhrase(t, p)
		}) {
			m.retitled = true
		}
	}

	return m
}

// compareIDs checks the observed ASINs, ISBNs and Open Library editions. One
// that the candidates know excludes every edition without it, also an edition
// with no such identifier at all. Only one on a single edition is proof.
func (v *view) compareIDs(e cataloglab.Entry, check func(string, bool, bool)) (holds bool) {
	own := map[string]map[string]bool{}

	for _, id := range entryIDs(e) {
		if own[id[0]] == nil {
			own[id[0]] = map[string]bool{}
		}

		own[id[0]][id[1]] = true
	}

	for _, kind := range []string{"asin", "isbn", "ol_edition"} {
		for id := range v.o.ids {
			if id[0] != kind || v.known.printed[id] {
				continue
			}

			if own[kind][id[1]] {
				holds = true
				check(kind, v.known.namesEdition(id), false)

				continue
			}

			h := v.known.holders[id]
			elsewhere := h != nil && len(h.editions) > 0 && !h.editions[e.EditionID]
			check(kind, false, elsewhere || len(own[kind]) > 0)
		}
	}

	return holds
}

// compareRecording checks the observed LibriVox number. A usable number belongs
// to its edition alone, so it excludes every other one. An unusable number
// excludes nothing, since that would help a rival; it reports the contradiction.
func (v *view) compareRecording(e cataloglab.Entry, check func(string, bool, bool)) (other bool) {
	for _, n := range v.o.recordings {
		owners := v.w.recordings[n]
		mine := slices.Contains(owners, e.EditionID)

		switch {
		case v.known.printed[[2]string{librivoxKind, n}]:
			other = other || (v.w.numbered[e.EditionID] && !mine)
		case mine:
			// Another row of the same edition lends no proof to this one.
			check(librivoxKind, slices.Contains(entryIDs(e), [2]string{librivoxKind, n}), false)
		default:
			check(librivoxKind, false, len(owners) > 0 || v.w.numbered[e.EditionID])
		}
	}

	return other
}

func compareReaders(f facts, e cataloglab.Entry, check func(string, bool, bool)) {
	var (
		own  [][]string
		cast bool
	)

	for _, p := range people(e.Narrator) {
		name := strings.Join(p, " ")
		cast = cast || castNames[name]

		if !castNames[name] && !nobody[name] {
			own = addPhrase(own, p)
		}
	}

	if f.cast {
		check("cast", cast, !cast && len(own) == 1)
	}

	if len(f.readers) == 0 || len(own) == 0 {
		return
	}

	matched, unclear := 0, false

	for _, n := range f.readers {
		switch g := bestPerson(n, own); {
		case g >= variantName:
			matched++
		case g == weakName:
			unclear = true
		}
	}

	switch {
	case matched == len(f.readers) && matched >= len(own) && !cast:
		check("narrator", true, false)
	case matched == len(f.readers) || (matched >= len(own) && !cast):
		check("narrator_partial", true, false)
	case !unclear && !(cast && matched > 0):
		check("narrator", false, true)
	}
}

func compareDate(f facts, own string, check func(string, bool, bool)) {
	if len(own) < 4 {
		return
	}

	if len(f.date) >= 4 {
		n := min(len(f.date), len(own))
		same := f.date[:n] == own[:n]
		check("date", same, !same)

		if same && n >= 10 {
			check("full_date", true, false)
		}
	}

	for _, y := range f.years {
		// An earlier year is normally the first publication of the text. A
		// later one points to a reissue that this entry does not describe.
		check("date", y == own[:4] && len(f.date) < 4, y > own[:4])
	}
}

// sufficient says whether an edition is named by its own attributes. Language,
// abridgement or being the only known edition is never enough.
func (m match) sufficient() bool {
	a := m.agree
	id := a["asin"] || a["isbn"] || a["ol_edition"] || a[librivoxKind]
	release := a["publisher"] || a["date"]

	return id || (!m.silent || a["duration"]) &&
		(a["narrator"] || (a["duration"] && (release || a["cast"] || a["narrator_partial"])) ||
			((a["cast"] || a["narrator_partial"]) && release) || (a["publisher"] && a["full_date"]))
}

var (
	idAttributes       = []string{"asin", "isbn", "ol_edition", librivoxKind}
	separateAttributes = []string{"asin", "isbn", "ol_edition", librivoxKind, "duration", "publisher", "date", "full_date", "version"}
	orderedAttributes  = []string{
		"asin", "isbn", "ol_edition", librivoxKind, "narrator", "narrator_partial", "cast", "language", "abridgement",
		"version", "publisher", "date", "duration",
	}
)

// beats needs an identifying attribute that the rival lacks and none the other
// way round. A missing language or abridgement does not rule a rival out.
func (m match) beats(rival match) bool {
	won := false

	for _, a := range separateAttributes {
		if rival.agree[a] && !m.agree[a] {
			return false
		}

		won = won || (m.agree[a] && !rival.agree[a])
	}

	return won && (!rival.agree["narrator"] || m.agree["narrator"])
}

func (m match) excluded() bool { return m.conflicts || m.retitled || m.foreign }

func (m match) byID() bool {
	return slices.ContainsFunc(idAttributes, func(a string) bool { return m.agree[a] })
}

// disputed reports evidence against an edition that would otherwise win: its
// own row with the identifier is contradicted, or the identifier names this
// edition while the other attributes name one that it excluded.
func (m match) disputed(all []match) bool {
	return slices.ContainsFunc(all, func(other match) bool {
		if other.id == m.id {
			return other.holds && other.excluded()
		}

		if !m.byID() || other.conflicts {
			return false
		}

		// A reader outweighs a translated title written in the original.
		if other.agree["narrator"] && !m.agree["narrator"] {
			return true
		}

		if other.retitled {
			return false
		}

		plain := other
		plain.agree = maps.Clone(other.agree)

		for _, a := range idAttributes {
			delete(plain.agree, a)
		}

		return plain.sufficient() && slices.ContainsFunc(separateAttributes, func(a string) bool {
			return plain.agree[a] && !m.agree[a]
		})
	})
}

// editionKinds number an edition, not a work. Some of them prove nothing here
// but still contradict.
var editionKinds = set("asin isbn ol_edition librivox barcode mb_release")

// belongsElsewhere reports an edition that the catalogue files under several
// works, or an observed identifier known from other spoken editions only.
func (v *view) belongsElsewhere(edition string) bool {
	if len(v.known.filed[edition]) > 1 {
		return true
	}

	for id := range v.o.allIDs {
		h := v.known.holders[id]
		if editionKinds[id[0]] && h != nil && !h.readable && len(h.editions) > 0 && !h.editions[edition] {
			return true
		}
	}

	return false
}

// sharedID reports an observed identifier that several spoken editions carry.
func (v *view) sharedID() bool {
	for id := range v.o.ids {
		if h := v.known.holders[id]; (id[0] == "asin" || id[0] == "isbn" || id[0] == "ol_edition") &&
			h != nil && !h.readable && len(h.editions) > 1 {
			return true
		}
	}

	return false
}

// readByRival reports an observed reader whom this edition, which does name its
// readers, does not list while another recording of the work does.
func (v *view) readByRival(f facts, edition string) bool {
	var own, rivals [][]string

	for _, e := range v.w.entries {
		if e.EditionID == "" || isTextFormat(e.Format) {
			continue
		}

		for _, p := range people(e.Narrator) {
			switch n := strings.Join(p, " "); {
			case castNames[n] || nobody[n]:
			case e.EditionID == edition:
				own = addPhrase(own, p)
			default:
				rivals = addPhrase(rivals, p)
			}
		}
	}

	return len(own) > 0 && slices.ContainsFunc(f.sure, func(n []string) bool {
		return bestPerson(n, own) == differentPerson && bestPerson(n, rivals) >= variantName
	})
}

// edition returns the single proven edition, its evidence and whether that
// evidence is stronger than one matching narrator.
func (v *view) edition() (id string, evidence []string, sure bool, reason string) {
	f := v.facts()

	var matched, all []match

	known, contradicted := false, false

	for _, e := range v.w.entries {
		if e.EditionID == "" || isTextFormat(e.Format) {
			continue
		}

		known = true

		m := v.compare(f, e)
		all = append(all, m)

		if !m.excluded() {
			matched = append(matched, m)
		} else if m.sufficient() {
			contradicted = true
		}
	}

	if !known {
		return "", nil, false, ReasonEditionUnproved
	}

	if len(matched) == 0 || len(v.o.recordings) > 1 {
		return "", nil, false, ReasonEditionConflict
	}

	if !slices.ContainsFunc(matched, match.sufficient) {
		if contradicted {
			return "", nil, false, ReasonEditionConflict
		}

		if v.sharedID() {
			return "", nil, false, ReasonEditionAmbiguous
		}

		return "", nil, false, ReasonEditionUnproved
	}

	for _, m := range matched {
		rivals := slices.ContainsFunc(matched, func(other match) bool { return other.id != m.id && !m.beats(other) })
		if !m.sufficient() || rivals {
			continue
		}

		if m.otherCopy || m.disputed(all) || v.belongsElsewhere(m.id) || v.readByRival(f, m.id) {
			return "", nil, false, ReasonEditionConflict
		}

		byID := m.byID()
		if (v.o.in.Truncated || f.partial) && !byID {
			return "", nil, false, ReasonEditionPartial
		}

		for _, a := range orderedAttributes {
			if m.agree[a] {
				evidence = append(evidence, "edition:"+a)
			}
		}

		return m.id, evidence, byID || len(evidence) > 1, ""
	}

	return "", nil, false, ReasonEditionAmbiguous
}
