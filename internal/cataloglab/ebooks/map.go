//go:build cataloglab

// Package ebooks resolves book names offline to a catalogue work and, only when
// the evidence names it, an edition. It adds edition checks around the parser
// and matcher used by admission.BookCatalogMapper.
package ebooks

import (
	"context"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/admission"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
)

const category = "ebook"

var _ cataloglab.Mapper = Map

var (
	bookExts = wordSet("epub azw3 mobi pdf")
	// A name can carry a refused extension even without a file list.
	refusedExtRe = regexp.MustCompile(`(?i)\.(?:zip|rar|7z|tar|t?gz|bz2|xz|iso|cb[rz7t]|exe|msi|bat|cmd|scr|ps1|vbs|js|jar|sh|py|apk|dmg|lnk|url|webloc|desktop|html?)[\s.]*$`)
	comicRe      = regexp.MustCompile(`(?i)\b(?:graphic\s+novels?|manga|manhwa|comics|comic\s+book|trade\s+paperback|tpb|cb[rz])\b`)
	courseRe     = regexp.MustCompile(`(?i)\b(?:video\s+course|online\s+course|course\s*(?:ware|materials?)|masterclass|lecture\s+(?:series|notes)|video\s+lectures?|tutorial\s+series)\b`)
	wordBreakRe  = regexp.MustCompile(`[_.\s]+`)
	dirNoise     = wordSet("fiction nonfiction novels library downloads books fantasy mystery thriller romance history")
)

// text is one observed string with its identifiers and tags separated.
type text struct {
	kind   string // name, title, creator, file or dir
	tokens []string
	info   parsers.EbookInfo
}

// evidence is the whole observation, read once and shared by every work.
type evidence struct {
	texts                []text
	ids                  map[string][]string
	brokenISBN           bool
	languages, formats   []string
	formatConflict       bool
	dates                []string
	series, volume       string
	publisher, version   string
	abridgement          string
	structured, complete bool
	truncated            bool
}

// Map returns the work and edition that the observation proves, or the reason
// it proves none. It reads its arguments only and keeps no state.
func Map(in cataloglab.Input, entries []cataloglab.Entry) cataloglab.Result {
	if reason := refuse(in); reason != "" {
		return abstain(reason)
	}
	if reason := cataloglab.FileProblem(category, in); reason != "" {
		return abstain(reason)
	}
	ev, reason := observe(in)
	if reason != "" {
		return abstain(reason)
	}
	for _, e := range entries {
		if e.Category != category && sharesAny(storeIDs(rowIDs(e)), storeIDs(ev.ids)) {
			return abstain("category_conflict")
		}
	}
	return resolve(ev, entries)
}

// A direct edition key and its typed aliases name one edition across media.
func competingEdition(result cataloglab.Result, entries []cataloglab.Entry) bool {
	key := func(s string) string {
		if _, v, ok := identifier(cataloglab.ID{Kind: "ol_edition", Value: s}); ok {
			return v
		}
		return strings.TrimSpace(s)
	}
	edition := key(result.EditionID)
	claims := map[string]bool{edition: true}
	for _, e := range entries {
		if e.Category != category || strings.TrimSpace(e.WorkID) != result.WorkID || key(e.EditionID) != edition {
			continue
		}
		for _, v := range rowIDs(e)["ol_edition"] {
			claims[v] = true
		}
	}
	for _, e := range entries {
		if e.Category == category && strings.TrimSpace(e.WorkID) == result.WorkID {
			continue
		}
		if claims[key(e.EditionID)] {
			return true
		}
		for _, v := range rowIDs(e)["ol_edition"] {
			if claims[v] {
				return true
			}
		}
	}
	return false
}

func abstain(reason string) cataloglab.Result {
	return cataloglab.Result{Category: category, Confidence: "none", Reason: reason}
}

// refuse rejects observations that are not one readable book.
func refuse(in cataloglab.Input) string {
	if in.Category != category {
		return "category_conflict"
	}
	if strings.TrimSpace(in.Narrator) != "" || in.Duration > 0 || in.Discs > 0 || len(in.Tracks) > 0 {
		return "category_conflict"
	}
	if f := strings.TrimSpace(in.Format); f != "" && formatClass(f) == "" {
		return "unsupported_format"
	}
	if refusedExtRe.MatchString(in.Name) {
		return "unsupported_file"
	}
	names := []string{in.Name, in.Title}
	perExt := map[string]int{}
	for _, f := range in.Files {
		p := strings.ReplaceAll(f.Path, `\`, "/")
		ext := strings.ToLower(strings.TrimPrefix(path.Ext(p), "."))
		if !bookExts[ext] {
			return "unsupported_file"
		}
		if perExt[ext]++; perExt[ext] > 1 {
			return "multiple_books"
		}
		names = append(names, strings.Split(p, "/")...)
	}
	for _, n := range names {
		words := wordBreakRe.ReplaceAllString(n, " ")
		switch {
		case admission.IsBookPackLab(n):
			return "collection"
		case comicRe.MatchString(words):
			return "comic"
		case courseRe.MatchString(words):
			return "course"
		}
	}
	return ""
}

func observe(in cataloglab.Input) (*evidence, string) {
	ev := &evidence{
		ids: map[string][]string{}, series: in.Series, publisher: in.Publisher,
		version: versionKey(in.Version), abridgement: strings.ToLower(strings.TrimSpace(in.Abridgement)),
		structured: strings.TrimSpace(in.Title) != "" && strings.TrimSpace(in.Creator) != "",
		complete:   in.Complete,
	}
	name := strings.TrimSpace(in.Name)
	ev.truncated = in.Truncated || strings.HasSuffix(name, "…") || strings.HasSuffix(name, "...")
	var ok bool
	if ev.volume, ok = fieldVolume(in.Volume); !ok {
		return nil, "collection"
	}
	for _, id := range in.IDs {
		kind, value, valid := identifier(id)
		switch {
		case valid:
			addID(ev.ids, kind, value)
		case kind != "" && kind != audibleASIN:
			ev.brokenISBN = true
		}
	}
	if d := strings.TrimSpace(in.Date); d != "" {
		ev.dates = append(ev.dates, d)
	}
	if l := language(in.Language); l != "" {
		ev.languages = append(ev.languages, l)
	}

	seen := map[string]bool{}
	read := func(kind, raw string) {
		if raw = strings.TrimSpace(raw); raw == "" || seen[raw] {
			return
		}
		seen[raw] = true
		t := parsers.ParseEbookLabText(raw)
		for _, isbn := range t.ISBNs {
			addID(ev.ids, "isbn", isbn)
		}
		ev.brokenISBN = ev.brokenISBN || t.InvalidISBN
		for _, l := range t.Languages {
			ev.languages = addUnique(ev.languages, l)
		}
		for _, f := range append(t.Formats, t.Info.Format) {
			if f != "" && len(in.Files) == 0 {
				ev.formats = addUnique(ev.formats, formatClass(f))
			}
		}
		for _, y := range t.Years {
			ev.dates = addUnique(ev.dates, strconv.Itoa(y))
		}
		if tokens := fold(t.Text); len(tokens) > 0 {
			ev.texts = append(ev.texts, text{kind: kind, tokens: tokens, info: t.Info})
		}
	}
	// ParseEbookLabText strips the extension before reading format tags.
	if ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), ".")); len(in.Files) == 0 && bookExts[ext] {
		ev.formats = append(ev.formats, formatClass(ext))
	}
	read("name", in.Name)
	read("title", in.Title)
	read("creator", in.Creator)
	for _, f := range in.Files {
		p := strings.ReplaceAll(f.Path, `\`, "/")
		ext := path.Ext(p)
		ev.formats = addUnique(ev.formats, formatClass(ext))
		dir, base := path.Split(strings.TrimSuffix(p, ext))
		read("file", base)
		for _, d := range strings.Split(dir, "/") {
			read("dir", d)
		}
	}
	// A generic digital label cannot override a concrete file format.
	if f := formatClass(in.Format); f != "" && (f != "digital" || len(ev.formats) == 0) && !slices.Contains(ev.formats, f) {
		ev.formatConflict = len(ev.formats) > 0
		ev.formats = append(ev.formats, f)
	}
	return ev, ""
}

// assessment is how well the whole observation fits one work.
type assessment struct {
	w           *work
	title       *titleForm
	titleTokens [][]string
	author      int
	form        []string
	series      bool
	volume      bool
	dates       []string
	languages   []string
	versions    []string
	publishers  []string
	sawAuthor   bool // a credited author appears, even in a rejected text
	reason      string
}

// named reports whether the text alone proves the work: an agreeing title with
// its author, or with both series and volume.
func (a *assessment) named() bool {
	if a.title == nil || a.author == 0 && !(a.series && a.volume) {
		return false
	}
	return a.title.tier < tierMain || a.series && a.volume || a.yearOnFile()
}

func (a *assessment) yearOnFile() bool {
	return slices.ContainsFunc(a.w.rows, func(e cataloglab.Entry) bool {
		return rowYear(e) > 0 && slices.ContainsFunc(a.dates, func(d string) bool { return strings.HasPrefix(d, strconv.Itoa(rowYear(e))) })
	})
}

func assess(ev *evidence, w *work) *assessment {
	a := &assessment{w: w, dates: slices.Clone(ev.dates), languages: slices.Clone(ev.languages)}
	if ev.version != "" {
		a.versions = append(a.versions, ev.version)
	}
	if ev.publisher != "" {
		a.publishers = append(a.publishers, strings.Join(publisherKey(ev.publisher), " "))
	}
	fail := func(reason string) {
		if a.reason == "" {
			a.reason = reason
		}
	}
	if known := w.ids["ol_work"]; len(known) > 0 && slices.ContainsFunc(ev.ids["ol_work"], func(v string) bool { return !slices.Contains(known, v) }) {
		fail("identifier_conflict")
	}
	if s := seriesForms(ev.series); len(s) > 0 && len(w.series) > 0 {
		a.series = slices.ContainsFunc(s, func(p []string) bool {
			return slices.ContainsFunc(w.series, func(q []string) bool { return slices.Equal(p, q) })
		})
		if !a.series {
			fail("series_conflict")
		}
	}
	if ev.volume != "" && len(w.volumes) > 0 {
		if a.volume = slices.Contains(w.volumes, ev.volume); !a.volume {
			fail("volume_conflict")
		}
	}
	for _, t := range ev.texts {
		r := explain(t.tokens, t.info, w)
		if r.title != nil && (a.title == nil || r.title.tier < a.title.tier) {
			a.title = r.title
		}
		a.sawAuthor = a.sawAuthor || r.author > 0
		if r.explained() || onlySurnames(r.residual, w) && r.conflict == "" {
			if r.title != nil {
				a.titleTokens = append(a.titleTokens, r.title.tokens)
			}
			if r.author > a.author {
				a.author, a.form = r.author, r.form
			}
			a.series, a.volume = a.series || r.series, a.volume || r.volume
			for _, y := range r.years {
				a.dates = addUnique(a.dates, strconv.Itoa(y))
			}
			for _, l := range r.languages {
				a.languages = addUnique(a.languages, l)
			}
			for _, v := range r.versions {
				a.versions = addUnique(a.versions, v)
			}
			if r.publisher != "" {
				a.publishers = addUnique(a.publishers, strings.Join(publisherKey(r.publisher), " "))
			}
			if t.kind == "title" && r.title == nil {
				fail("title_conflict")
			}
			continue
		}
		if uninformative(t, r, w) {
			continue
		}
		switch {
		case r.conflict != "":
			fail(r.conflict)
		case t.kind == "creator":
			fail("creator_conflict")
		case r.title != nil && r.author == 0 && len(w.people) > 0:
			fail("creator_conflict")
		case r.title != nil:
			fail("unexplained_text")
		default:
			fail("title_conflict")
		}
	}
	return a
}

// onlySurnames tolerates a bare surname without counting it as proof.
func onlySurnames(residual []string, w *work) bool {
	return !slices.ContainsFunc(residual, func(t string) bool { return !slices.Contains(w.surnames, t) })
}

// uninformative covers generic stems, shelf folders, codes such as "b00417",
// and the title or author written as one word.
func uninformative(t text, r *reading, w *work) bool {
	if t.kind == "title" || t.kind == "creator" {
		return false
	}
	if t.kind == "dir" && !slices.ContainsFunc(t.tokens, func(s string) bool { return !dirNoise[s] && !noiseWords[s] }) {
		return true
	}
	if len(t.tokens) != 1 {
		return false
	}
	word := t.tokens[0]
	letters, digits := 0, 0
	for _, c := range word {
		if unicode.IsDigit(c) {
			digits++
		} else {
			letters++
		}
	}
	if genericNames[word] || letters > 0 && digits >= 2 {
		return true
	}
	return slices.ContainsFunc(w.titles, func(f titleForm) bool {
		return len(f.tokens) > 1 && strings.Join(f.tokens, "") == word
	})
}

// storeIDs files Audible ASINs with the other ASINs: a store ID names one
// product in one category, whichever label it carries.
func storeIDs(ids map[string][]string) map[string][]string {
	out := maps.Clone(ids)
	for _, v := range ids[audibleASIN] {
		out["asin"] = addUnique(slices.Clone(out["asin"]), v)
	}
	return out
}

func sharesAny(a, b map[string][]string) bool {
	for kind, values := range a {
		if slices.ContainsFunc(values, func(v string) bool { return slices.Contains(b[kind], v) }) {
			return true
		}
	}
	return false
}

func resolve(ev *evidence, entries []cataloglab.Entry) cataloglab.Result {
	works := buildWorks(entries)
	if len(works) == 0 {
		return abstain("no_candidates")
	}
	byID, hit := identified(ev, works)
	if hit && len(byID) == 0 {
		return abstain("identifier_conflict")
	}
	if ev.truncated && !hit && !ev.structured {
		return abstain("truncated_evidence")
	}
	all := make([]*assessment, len(works))
	var fits []*assessment
	for i, w := range works {
		all[i] = assess(ev, w)
		if all[i].reason != "" || hit && !slices.Contains(byID, w) || !hit && !all[i].named() {
			continue
		}
		fits = append(fits, all[i])
	}
	if len(fits) == 0 {
		return abstain(why(all, byID, hit))
	}
	if len(fits) > 1 {
		fits = narrow(fits)
	}
	if len(fits) != 1 {
		return abstain("ambiguous_work")
	}
	a := fits[0]
	if slices.ContainsFunc(a.w.titles, func(t titleForm) bool { return t.tier == tierExact && admission.IsBookPackLab(t.text) }) {
		return abstain("collection")
	}
	strategy, ok := confirm(ev, a, all, hit)
	if !ok {
		return abstain("mapper_abstained")
	}
	return a.result(ev, strategy, hit, all, entries)
}

// identified returns the works that every recognized identifier agrees on.
func identified(ev *evidence, works []*work) (out []*work, hit bool) {
	out = works
	for _, kind := range workKinds {
		for _, v := range ev.ids[kind] {
			var owners []*work
			for _, w := range works {
				if slices.Contains(w.ids[kind], v) {
					owners = append(owners, w)
				}
			}
			if len(owners) > 0 {
				hit = true
				out = slices.DeleteFunc(slices.Clone(out), func(w *work) bool { return !slices.Contains(owners, w) })
			}
		}
	}
	if !hit {
		return nil, false
	}
	return out, true
}

// narrow prefers the closest title, then an explicitly matching year.
func narrow(fits []*assessment) []*assessment {
	keep := func(list []*assessment, want func(*assessment) bool) []*assessment {
		out := slices.DeleteFunc(slices.Clone(list), func(a *assessment) bool { return !want(a) })
		if len(out) == 0 {
			return list
		}
		return out
	}
	fits = keep(fits, (*assessment).named)
	best := tierMain
	for _, a := range fits {
		if a.title != nil {
			best = min(best, a.title.tier)
		}
	}
	fits = keep(fits, func(a *assessment) bool { return a.title != nil && a.title.tier == best })
	return keep(fits, (*assessment).yearOnFile)
}

// confirm asks the real book mapper for the same answer. Works that the
// observation contradicts are left out; every other candidate stays a rival.
func confirm(ev *evidence, a *assessment, all []*assessment, hit bool) (string, bool) {
	rivals := make([]admission.LabBookWork, 0, len(all))
	byYear := a.title != nil && a.yearOnFile()
	for _, o := range all {
		contradicted := o != a && (o.reason != "" || byYear && o.title != nil && len(o.dates) > 0 && !o.yearOnFile())
		if !contradicted {
			rivals = append(rivals, o.w.indexed(o.series && o.volume))
		}
	}
	index := admission.NewLabBookIndex(rivals)
	if hit {
		for _, isbn := range slices.Sorted(slices.Values(ev.ids["isbn"])) {
			if !slices.Contains(a.w.ids["isbn"], isbn) {
				continue
			}
			id, strategy, err := admission.ResolveBookLab(context.Background(), index, parsers.EbookInfo{ISBN13: isbn})
			if err == nil && id == a.w.id {
				return strategy, true
			}
		}
		// An explicit work, edition or store ID decides between equal titles. An
		// ISBN that the catalogue gives to two works needs the title to agree.
		for _, kind := range []string{"asin", "ol_edition", "ol_work"} {
			if slices.ContainsFunc(ev.ids[kind], func(v string) bool { return slices.Contains(a.w.ids[kind], v) }) {
				return "identifier", true
			}
		}
		if !a.named() {
			return "", false
		}
	}
	info := parsers.EbookInfo{Title: a.title.text, Author: strings.Join(a.form, " ")}
	id, strategy, err := admission.ResolveBookLab(context.Background(), index, info)
	return strategy, err == nil && id == a.w.id
}

// why picks the most specific reason over all candidates.
func why(all []*assessment, byID []*work, hit bool) string {
	best, rank := "no_match", 0
	offer := func(reason string, r int) {
		if r > rank || r == rank && reason < best {
			best, rank = reason, r
		}
	}
	for _, a := range all {
		switch {
		case hit && slices.Contains(byID, a.w):
			offer(a.reason, 5)
		case hit:
		case a.title != nil && a.reason != "":
			offer(a.reason, 3+boolInt(a.sawAuthor))
		case a.title != nil && a.author == 0:
			offer("creator_missing", 2)
		case a.title != nil:
			offer("subtitle_unconfirmed", 2)
		}
	}
	return best
}

// A disputed edition cannot break a tie between works. Require a work ID
// with a single owner or the same winner on the text evidence alone.
func (a *assessment) independentWork(ev *evidence, all []*assessment) bool {
	for _, id := range ev.ids["ol_work"] {
		if slices.Contains(a.w.ids["ol_work"], id) && !slices.ContainsFunc(all, func(b *assessment) bool {
			return b != a && slices.Contains(b.w.ids["ol_work"], id)
		}) {
			return true
		}
	}
	if !a.named() {
		return false
	}
	var named []*assessment
	for _, b := range all {
		if b.reason == "" && b.named() {
			named = append(named, b)
		}
	}
	if len(named) > 1 {
		named = narrow(named)
	}
	return len(named) == 1 && named[0] == a
}

func (a *assessment) hasCompetingMatchedEdition(ev *evidence, entries []cataloglab.Entry) bool {
	editionKinds := []string{"isbn", "asin", "ol_edition"}
	for _, e := range a.w.rows {
		if strings.TrimSpace(e.EditionID) == "" {
			continue
		}
		ids := rowIDs(e)
		matched := false
		for _, kind := range editionKinds {
			if slices.ContainsFunc(ev.ids[kind], func(v string) bool { return slices.Contains(ids[kind], v) }) {
				matched = true
				break
			}
		}
		if matched && competingEdition(cataloglab.Result{WorkID: a.w.id, EditionID: e.EditionID}, entries) {
			return true
		}
	}
	return false
}

func (a *assessment) result(ev *evidence, strategy string, hit bool, all []*assessment, entries []cataloglab.Entry) cataloglab.Result {
	editionID, how, reason := a.edition(ev)
	out := cataloglab.Result{Category: category, WorkID: a.w.id, EditionID: editionID, CreatorID: a.w.creatorID(), Confidence: "medium", Reason: reason}
	if editionID != "" && competingEdition(out, entries) {
		out.EditionID, out.Reason, how = "", "edition_conflict", "contradicted"
	}
	if how != "contradicted" && a.hasCompetingMatchedEdition(ev, entries) {
		out.EditionID, out.Reason, how = "", "edition_conflict", "contradicted"
	}
	if how == "contradicted" && !a.independentWork(ev, all) {
		return abstain(out.Reason)
	}
	// High needs two independent proofs of the work and a complete observation.
	if hit && a.named() && ev.complete && !ev.truncated && how != "contradicted" && how != "split" {
		out.Confidence = "high"
	}
	add := func(ok bool, label string) {
		if ok {
			out.Evidence = append(out.Evidence, label)
		}
	}
	add(true, "mapper:"+strategy)
	for _, kind := range workKinds {
		if kind == "ol_edition" && out.Reason == "edition_conflict" {
			continue
		}
		add(slices.ContainsFunc(ev.ids[kind], func(v string) bool { return slices.Contains(a.w.ids[kind], v) }), kind)
	}
	add(a.title != nil && !a.title.alias, "title")
	add(a.title != nil && a.title.alias, "title_alias")
	add(a.author == 2, "creator")
	add(a.author == 1, "creator_initials")
	add(a.series, "series")
	add(a.volume, "volume")
	add(a.yearOnFile(), "year")
	add(how == "statement", "edition_statement")
	return out
}

func (w *work) creatorID() string {
	id := ""
	for _, e := range w.rows {
		c := strings.TrimSpace(e.CreatorID)
		if c != "" && id != "" && c != id {
			return ""
		}
		if c != "" {
			id = c
		}
	}
	return id
}
