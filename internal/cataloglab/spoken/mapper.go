//go:build cataloglab

// Package spoken maps spoken-book observations to audiobook catalogue
// entities. It works offline on a supplied candidate set and only names an
// entity that the observations themselves prove.
package spoken

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// Category is the exact category handled by Map.
const Category = "audiobook"

// Confidence tiers.
const (
	High   = "high"
	Medium = "medium"
	None   = "none"
)

// Reasons for an abstention.
const (
	ReasonCategory       = "category_mismatch"
	ReasonNoCandidates   = "no_audiobook_candidates"
	ReasonNotAudio       = "no_audio_evidence"
	ReasonVideo          = "video_files"
	ReasonMultiple       = "multiple_works"
	ReasonMusic          = "music_evidence"
	ReasonPodcast        = "podcast_evidence"
	ReasonCourse         = "course_evidence"
	ReasonDerivative     = "derivative_work"
	ReasonTruncated      = "truncated_title"
	ReasonIDConflict     = "identifier_conflict"
	ReasonSeriesConflict = "series_conflict"
	ReasonVolumeConflict = "series_position_conflict"
	ReasonAuthorConflict = "author_conflict"
	ReasonTitleConflict  = "title_conflict"
	ReasonAuthorUnproved = "author_unproved"
	ReasonTitlePartial   = "title_incomplete"
	ReasonTitleUnproved  = "title_unproved"
	ReasonAmbiguousWork  = "ambiguous_work"
)

// Reasons for a proven work without an edition.
const (
	ReasonEditionUnproved  = "edition_unproved"
	ReasonEditionAmbiguous = "edition_ambiguous"
	ReasonEditionConflict  = "edition_conflict"
	ReasonEditionPartial   = "edition_incomplete_evidence"
)

// reasonOrder puts the most specific explanation first when every candidate
// fails.
var reasonOrder = []string{
	ReasonMultiple, ReasonVideo, ReasonMusic, ReasonPodcast, ReasonCourse, ReasonDerivative, ReasonTruncated,
	ReasonIDConflict, ReasonVolumeConflict, ReasonSeriesConflict, ReasonAuthorConflict,
	ReasonTitleConflict, ReasonAuthorUnproved, ReasonTitlePartial, ReasonTitleUnproved,
}

// work joins the entries of one catalogue work into one vocabulary.
type work struct {
	id          string
	entries     []cataloglab.Entry
	titles      [][]string
	spelled     [][]string // the titles with their positions spelled alike
	shortTitles [][]string
	parts       []titlePart
	authors     [][]string
	narrators   [][]string
	surnames    map[string]bool // words a known person's name can end with
	series      [][]string
	publishers  [][]string
	volumes     map[string]bool
	ids         map[[2]string]bool
	recordings  map[string][]string // LibriVox number to the editions that carry it
	numbered    map[string]bool     // editions with any LibriVox number

	addsSubtitle bool // accept a subtitle that the work does not know; see loosened
}

var (
	abridgedTagRe = regexp.MustCompile(`(?i)\s*[(\[]\s*(?:un)?abridged\s*[)\]]`)
	seriesTagRe   = regexp.MustCompile(`(?i)\s*[(\[][^()\[\]]*(?:\bbook\b|\bvol(?:ume)?\b|#)[^()\[\]]*[)\]]\s*$`)
	novelTagRe    = regexp.MustCompile(`(?i)\s*[:,-]\s*a novel\s*$`)
)

func addPhrase(list [][]string, p []string) [][]string {
	if len(p) == 0 || slices.ContainsFunc(list, func(q []string) bool { return slices.Equal(p, q) }) {
		return list
	}

	return append(list, p)
}

func titlePhrase(e cataloglab.Entry, title string) []string {
	return withoutArticle(words(plainTitle(e, title)))
}

// plainTitle removes the remarks that catalogues add to a title.
func plainTitle(e cataloglab.Entry, title string) string {
	title = abridgedTagRe.ReplaceAllString(title, "")
	if e.Series != "" && e.Volume != "" {
		title = seriesTagRe.ReplaceAllString(title, "")
	}

	return novelTagRe.ReplaceAllString(title, "")
}

func withoutArticle(w []string) []string {
	if len(w) > 1 && articles[w[0]] {
		return w[1:]
	}

	return w
}

func (w *work) addTitle(title []string) {
	if all := addPhrase(w.titles, title); len(all) > len(w.titles) {
		w.titles, w.spelled = all, append(w.spelled, numbered(title))
	}
}

func (w *work) learn(e cataloglab.Entry) {
	w.entries = append(w.entries, e)

	for _, title := range append([]string{e.Title}, e.TitleAliases...) {
		w.addTitle(titlePhrase(e, title))
		w.parts = append(w.parts, titleParts(plainTitle(e, title))...)
	}

	if main, _, ok := strings.Cut(e.Title, ":"); ok {
		w.shortTitles = addPhrase(w.shortTitles, titlePhrase(e, main))
	}

	for _, credit := range append([]string{e.Creator}, e.CreatorAliases...) {
		for _, p := range authorsOf(credit) {
			if !nobody[strings.Join(p, " ")] {
				w.authors = addPhrase(w.authors, p)
			}
		}
	}

	for _, p := range people(e.Narrator) {
		if n := strings.Join(p, " "); !nobody[n] && !castNames[n] {
			w.narrators = addPhrase(w.narrators, p)
		}
	}

	for _, p := range slices.Concat(w.authors, w.narrators) {
		if parts, _ := nameParts(p); len(parts) > 0 {
			w.surnames[parts[len(parts)-1]] = true
		}
	}

	w.series = addPhrase(w.series, words(e.Series))
	w.series = addPhrase(w.series, coreSeries(e.Series))
	w.publishers = addPhrase(addPhrase(w.publishers, words(e.Publisher)), company(e.Publisher))

	if v := volumeValue(e.Volume); v != "" {
		w.volumes[v] = true
	}

	for _, id := range entryIDs(e) {
		w.ids[id] = true

		if id[0] == librivoxKind && e.EditionID != "" && !isTextFormat(e.Format) {
			w.numbered[e.EditionID] = true
			if !slices.Contains(w.recordings[id[1]], e.EditionID) {
				w.recordings[id[1]] = append(w.recordings[id[1]], e.EditionID)
			}
		}
	}
}

// coreSeries drops the words that catalogues add freely: "The Ember Saga".
func coreSeries(s string) []string {
	w := words(s)
	if len(w) > 1 && articles[w[0]] {
		w = w[1:]
	}

	if len(w) > 1 && seriesWords[w[len(w)-1]] {
		w = w[:len(w)-1]
	}

	return w
}

func entryIDs(e cataloglab.Entry) [][2]string {
	var out [][2]string

	for _, id := range e.IDs {
		if k, v := identifier(id.Kind, id.Value); k != "" {
			out = append(out, [2]string{k, v})
		}
	}

	if v := strings.ToUpper(e.WorkID[strings.LastIndex(e.WorkID, "/")+1:]); olWorkRe.MatchString(v) {
		out = append(out, [2]string{"ol_work", v})
	}

	return out
}

// refuseRecordings adds the LibriVox numbers that cannot name one recording to
// refused: numbers on two editions or works, and every number of an edition
// that carries several. A row without an edition may list all numbers of its
// work.
func refuseRecordings(entries []cataloglab.Entry, refused map[[2]string]bool) {
	type edition struct{ work, id string }

	owners := map[string]edition{}
	numbers := map[edition]string{}

	for _, e := range entries {
		if isTextFormat(e.Format) {
			continue
		}

		own := edition{e.WorkID, e.EditionID}

		for _, id := range entryIDs(e) {
			if id[0] != librivoxKind {
				continue
			}

			owner, seen := owners[id[1]]

			switch {
			case !seen || (owner.work == own.work && owner.id == ""):
				owners[id[1]] = own
			case owner.work != own.work || (own.id != "" && owner.id != own.id):
				refused[id] = true
			}

			if own.id == "" {
				continue
			}

			if other, ok := numbers[own]; ok && other != id[1] {
				refused[id] = true
				refused[[2]string{librivoxKind, other}] = true
			}

			numbers[own] = id[1]
		}
	}
}

// holding lists who carries one identifier in the whole candidate set.
type holding struct {
	works    map[string]bool
	editions map[string]bool // spoken editions only
	unfiled  bool            // on an entry whose work is unknown
	readable bool            // on an entry that is no audiobook
}

// registry is what the whole candidate set says about identifiers.
type registry struct {
	// printed identifiers prove nothing: a readable edition also carries them,
	// or they are LibriVox numbers that do not name a single recording.
	printed map[[2]string]bool
	holders map[[2]string]*holding
	filed   map[string]map[string]bool // edition to its known works
}

func newRegistry(entries []cataloglab.Entry) *registry {
	g := &registry{
		printed: map[[2]string]bool{}, holders: map[[2]string]*holding{}, filed: map[string]map[string]bool{},
	}

	for _, e := range entries {
		if e.EditionID != "" && e.WorkID != "" {
			if g.filed[e.EditionID] == nil {
				g.filed[e.EditionID] = map[string]bool{}
			}

			g.filed[e.EditionID][e.WorkID] = true
		}

		all := entryIDs(e)

		for _, id := range e.IDs {
			if key, ok := anyIdentifier(id.Kind, id.Value); ok {
				all = append(all, key)
			}
		}

		for _, id := range all {
			h := g.holders[id]
			if h == nil {
				h = &holding{works: map[string]bool{}, editions: map[string]bool{}}
				g.holders[id] = h
			}

			if e.WorkID == "" {
				h.unfiled = true
			} else {
				h.works[e.WorkID] = true
			}

			if e.Category != Category || isTextFormat(e.Format) {
				h.readable = true
			} else if e.EditionID != "" {
				h.editions[e.EditionID] = true
			}
		}
	}

	return g
}

// namesWork reports that the editions with this identifier are filed under no
// work that lacks it. Otherwise the identifier leaves the work open.
func (g *registry) namesWork(id [2]string) bool {
	h := g.holders[id]

	for e := range h.editions {
		for w := range g.filed[e] {
			if !h.works[w] {
				return false
			}
		}
	}

	return true
}

// namesEdition reports that exactly one spoken edition carries the identifier.
func (g *registry) namesEdition(id [2]string) bool {
	h := g.holders[id]
	return h != nil && !h.readable && !g.printed[id] && len(h.editions) == 1 && len(h.works) <= 1
}

// buildWorks groups audiobook entries.
func buildWorks(entries []cataloglab.Entry) ([]*work, *registry) {
	known := newRegistry(entries)
	printed := known.printed
	sorted := make([]cataloglab.Entry, 0, len(entries))

	for _, e := range entries {
		if e.Category == Category {
			sorted = append(sorted, e)
		}

		if e.Category != Category || isTextFormat(e.Format) {
			for _, id := range entryIDs(e) {
				if id[0] != "ol_work" {
					printed[id] = true
				}
			}
		}
	}

	// A full textual key makes the result independent of the input order.
	slices.SortFunc(sorted, func(a, b cataloglab.Entry) int {
		if c := cmp.Or(cmp.Compare(a.WorkID, b.WorkID), cmp.Compare(a.EditionID, b.EditionID)); c != 0 {
			return c
		}

		return cmp.Compare(fmt.Sprintf("%#v", a), fmt.Sprintf("%#v", b))
	})

	refuseRecordings(sorted, printed)

	byKey := map[string]*work{}

	var works []*work

	for _, e := range sorted {
		key := "w\x00" + e.WorkID
		if e.WorkID == "" {
			key = "e\x00" + e.EditionID
			if e.EditionID == "" {
				continue
			}
		}

		if byKey[key] == nil {
			byKey[key] = &work{
				id: e.WorkID, volumes: map[string]bool{}, ids: map[[2]string]bool{}, surnames: map[string]bool{},
				recordings: map[string][]string{}, numbered: map[string]bool{},
			}
			works = append(works, byKey[key])
		}

		byKey[key].learn(e)
	}

	return works, known
}

type audioFile struct {
	folders   []string
	stem      string
	container bool
}

// observation is the input after reading, independent of any candidate.
type observation struct {
	in         cataloglab.Input
	name       text
	title      text
	files      []audioFile
	stems      []text
	folders    []string // distinct, in first-seen order
	folderText map[string]text
	ids        map[[2]string]bool
	allIDs     map[[2]string]bool // ids and the kinds that can only contradict
	recordings []string           // distinct LibriVox numbers; two contradict each other
	series     []string
	volume     string
	hasVideo   bool
	hasText    bool
	speech     bool // some observation says that this is a spoken book
}

func splitExt(p string) (string, string) {
	if i := strings.LastIndexByte(p, '.'); i > 0 && len(p)-i <= 6 {
		return p[:i], strings.ToLower(p[i+1:])
	}

	return p, ""
}

func observe(in cataloglab.Input) *observation {
	o := &observation{in: in, folderText: map[string]text{}, ids: map[[2]string]bool{}, allIDs: map[[2]string]bool{}}

	format := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(in.Format)), ".")
	o.hasVideo = videoFormats[format] || strings.HasPrefix(format, "video/")
	o.speech = bookFormats[format]
	name := strings.TrimSpace(in.Name)
	if base, ext := splitExt(name); audioFormats[ext] || textFormats[ext] || videoFormats[ext] {
		name = base
		o.hasVideo = o.hasVideo || videoFormats[ext]
		o.hasText = textFormats[ext]
		o.speech = o.speech || bookFormats[ext]
	}

	o.name, o.title = readText(name), readText(in.Title)
	o.series, o.volume = words(in.Series), volumeValue(in.Volume)

	for _, id := range in.IDs {
		if k, v := identifier(id.Kind, id.Value); k != "" {
			if k == librivoxKind && !o.ids[[2]string{k, v}] {
				o.recordings = append(o.recordings, v)
			}

			o.ids[[2]string{k, v}] = true
		}

		if key, ok := anyIdentifier(id.Kind, id.Value); ok {
			o.allIDs[key] = true
		}
	}

	maps.Copy(o.ids, o.name.identities)
	maps.Copy(o.ids, o.title.identities)

	for _, f := range in.Files {
		parts := strings.FieldsFunc(f.Path, func(r rune) bool { return r == '/' || r == '\\' })
		if len(parts) == 0 || strings.HasPrefix(parts[len(parts)-1], "._") {
			continue
		}

		stem, ext := splitExt(parts[len(parts)-1])
		o.hasVideo = o.hasVideo || videoFormats[ext]
		o.hasText = o.hasText || textFormats[ext]

		if !audioFormats[ext] {
			continue
		}

		a := audioFile{folders: parts[:len(parts)-1], stem: stem, container: bookFormats[ext]}
		t := readText(stem)
		maps.Copy(o.ids, t.identities)

		for _, d := range a.folders {
			if _, seen := o.folderText[d]; !seen {
				o.folderText[d] = readText(d)
				o.folders = append(o.folders, d)
				maps.Copy(o.ids, o.folderText[d].identities)
			}
		}

		o.files = append(o.files, a)
		o.stems = append(o.stems, t)
		o.speech = o.speech || a.container || len(t.narrators) > 0 || t.cast || t.byAuthor
	}
	for _, d := range o.folders {
		ft := o.folderText[d]
		o.speech = o.speech || len(ft.narrators) > 0 || ft.cast || ft.byAuthor
	}

	maps.Copy(o.allIDs, o.ids)

	nameWords := words(in.Name + " " + in.Title + " " + in.Format)
	for i, w := range nameWords {
		o.speech = o.speech || w == "audiobook" || w == "audiobooks" || abridgements[w] != "" ||
			(w == "audio" && i+1 < len(nameWords) && strings.HasPrefix(nameWords[i+1], "book"))
	}

	o.speech = o.speech || in.Category == Category || in.Narrator != "" || abridgementOf(in.Abridgement) != "" ||
		len(o.name.narrators) > 0 || o.name.cast || o.name.byAuthor ||
		len(o.title.narrators) > 0 || o.title.cast || o.title.byAuthor

	return o
}

// notSpoken applies the checks that need no candidate.
func (o *observation) notSpoken() string {
	if o.in.Category != "" && o.in.Category != Category {
		return ReasonCategory
	}

	if o.hasVideo {
		return ReasonVideo
	}

	if len(o.files) > 0 {
		return ""
	}

	filesKnown := len(o.in.Files) > 0 && o.in.Complete && !o.in.Truncated
	if filesKnown || o.hasText || isTextFormat(o.in.Format) || isTextFormat(o.in.Name) ||
		(!o.speech && o.in.Duration == 0 && !hasAudioWord(o.in.Name+" "+o.in.Format)) {
		return ReasonNotAudio
	}

	return ""
}

func hasAudioWord(s string) bool {
	return slices.ContainsFunc(words(s), func(w string) bool { return audioFormats[w] })
}

// Map returns the strongest identity that the input proves. Result.Category is
// always "audiobook"; an abstention has empty identities, confidence "none"
// and a reason. Neither argument is modified.
func Map(in cataloglab.Input, entries []cataloglab.Entry) cataloglab.Result {
	abstain := func(reason string) cataloglab.Result {
		return cataloglab.Result{Category: Category, Confidence: None, Reason: reason}
	}

	o := observe(in)
	if reason := o.notSpoken(); reason != "" {
		return abstain(reason)
	}
	if reason := cataloglab.FileProblem(Category, in); reason != "" {
		return abstain(reason)
	}

	// Evidence behind the reading limit must not be ignored. The check above
	// already refuses such names and paths.
	if len(in.Title) > maxText || len(in.Creator) > maxText {
		return abstain(ReasonTruncated)
	}

	works, known := buildWorks(entries)
	if len(works) == 0 {
		return abstain(ReasonNoCandidates)
	}

	identified, conflict := o.identify(works, known)
	if conflict {
		return abstain(ReasonMultiple)
	}

	views := make([]*view, len(works))
	for i, w := range works {
		views[i] = o.view(w)
		views[i].identified = identified[w]
	}

	if o.assignFiles(views) {
		return abstain(ReasonMultiple)
	}

	var proved []*view

	failures := map[string]bool{ReasonIDConflict: len(o.recordings) > 1}

	for _, v := range views {
		v.known = known
		if reason := v.judge(len(identified) > 0); reason != "" {
			failures[reason] = true
		} else {
			proved = append(proved, v)
		}
	}

	if len(proved) == 0 {
		if !failures[ReasonIDConflict] && len(identified) == 0 {
			if v := o.byPartialTitle(works, known); v != nil {
				return v.result()
			}
		}

		for _, reason := range reasonOrder {
			if failures[reason] {
				return abstain(reason)
			}
		}

		return abstain(ReasonTitleUnproved)
	}

	// Another book of the same author that the text names but cannot prove
	// does not weaken a proven one; two proven works do.
	if proved = preferSpecific(proved); len(proved) != 1 {
		return abstain(ReasonAmbiguousWork)
	}

	v := proved[0]

	// This can only veto. Dropping rivals by it would let a printed number
	// choose between two works.
	if v.namesOtherWork() {
		return abstain(ReasonIDConflict)
	}

	if !v.identified && v.notesOther(views) {
		return abstain(ReasonAmbiguousWork)
	}

	if in.Truncated && !v.identified && v.titleCouldContinue(views) {
		return abstain(ReasonTruncated)
	}

	return v.result()
}

// identify returns the works that carry an observed identifier. Identifiers of
// two different works mean several books or contradictory evidence. Several
// LibriVox numbers can show that, but never prove a work. Neither does the
// identifier of an edition that is also filed under a work without it.
func (o *observation) identify(works []*work, known *registry) (map[*work]bool, bool) {
	hit := map[*work]bool{}
	common := map[*work]int{}
	proven := map[*work]bool{}
	kinds := 0

	for id := range o.ids {
		if known.printed[id] {
			continue
		}

		any := false

		for _, w := range works {
			if w.ids[id] {
				hit[w] = true
				common[w]++
				any = true

				if (id[0] != librivoxKind || len(o.recordings) == 1) && known.namesWork(id) {
					proven[w] = true
				}
			}
		}

		if any {
			kinds++
		}
	}

	for w := range hit {
		if common[w] != kinds {
			return nil, true
		}
	}

	return proven, false
}

// view is the input as explained by one work.
type view struct {
	o          *observation
	w          *work
	name       reading
	title      reading
	creator    reading
	folders    map[string]reading
	stems      []reading
	identified bool
	known      *registry

	authorExact   bool
	authorVariant bool
	authorInitial bool // only initials and surname agree
	authorClash   bool
	authorFrom    []string
	owned         []bool // files whose own path names this work
	elsewhere     bool   // a file path names only other works
	evidence      []string
	medium        bool
}

func (o *observation) view(w *work) *view {
	v := &view{
		o: o, w: w,
		name:    w.explain(o.name, releaseText),
		title:   w.explain(o.title, releaseText),
		folders: map[string]reading{},
		owned:   make([]bool, len(o.files)),
	}

	for _, d := range o.folders {
		v.folders[d] = w.explain(o.folderText[d], folderText)
	}

	for _, s := range o.stems {
		// A lone file is named like a release, not like a chapter.
		lv := fileText
		if len(o.stems) == 1 {
			lv = folderText
		}

		v.stems = append(v.stems, w.explain(s, lv))
	}

	v.findAuthor()

	return v
}

func (v *view) findAuthor() {
	note := func(from string, readings ...reading) {
		found := false

		for _, r := range readings {
			for _, p := range r.pieces {
				if p.kind == pieceAuthor {
					found = true
					v.authorExact = v.authorExact || !p.variant
					v.authorVariant = v.authorVariant || (p.variant && !p.initials)
					v.authorInitial = v.authorInitial || p.initials
				}
			}
		}

		if found {
			v.authorFrom = append(v.authorFrom, "author:"+from)
		}
	}

	if credit := v.o.in.Creator; strings.TrimSpace(credit) != "" && !nobody[phrase(credit)] {
		v.creator = v.w.explain(readText(credit), releaseText)

		if !v.creator.clean() || !v.creator.has(pieceAuthor) {
			// A tag may also credit a translator or an unknown reader.
			known, strangers := reading{}, 0

			for _, p := range authorsOf(credit) {
				g, initials := bestAuthor(p, v.w.authors)

				switch {
				case g >= variantName:
					known.pieces = append(known.pieces, piece{kind: pieceAuthor, variant: true, initials: initials})
				case g == weakName || bestPerson(p, v.w.narrators) >= variantName:
				default:
					strangers++
				}
			}

			v.creator = known
			v.authorClash = len(known.pieces) == 0 && strangers > 0
		}

		note("field", v.creator)
	}

	note("field", v.title)
	note("name", v.name)

	var folders []reading
	for _, d := range v.o.folders {
		folders = append(folders, v.folders[d])
	}

	note("path", append(folders, v.stems...)...)
}

// credited reports any sign of the author, for checks that only refuse.
func (v *view) credited() bool { return v.authorExact || v.authorVariant || v.authorInitial }

// assignFiles decides which works each file's own path names and reports a
// pack when two files name different works.
func (o *observation) assignFiles(views []*view) bool {
	var named []map[*view]bool

	for i, f := range o.files {
		owners := map[*view]bool{}

		for depth := len(f.folders); depth >= 0 && len(owners) == 0; depth-- {
			at := func(v *view) reading {
				if depth == len(f.folders) {
					return v.stems[i]
				}

				return v.folders[f.folders[depth]]
			}

			var found []*view

			least := 1 << 20

			for _, v := range views {
				if r := at(v); r.titled() && (v.credited() || v.identified) {
					found = append(found, v)
					least = min(least, len(r.open))
				}
			}

			for _, v := range found {
				title, _ := at(v).title()
				longer := slices.ContainsFunc(found, func(other *view) bool {
					t, _ := at(other).title()
					return len(at(other).open) == least && containsPhrase(t, title)
				})

				if len(at(v).open) == least && !longer {
					owners[v] = true
				}
			}
		}

		if len(owners) == 0 {
			continue
		}

		for _, v := range views {
			v.owned[i] = owners[v]
			v.elsewhere = v.elsewhere || !owners[v]
		}

		named = append(named, owners)
	}

	for i := 1; i < len(named); i++ {
		shared := false
		for v := range named[i] {
			shared = shared || named[0][v]
		}

		if !shared {
			return true
		}
	}

	return false
}

// containsPhrase reports that long strictly contains short as whole words.
func containsPhrase(long, short string) bool {
	return long != short && strings.Contains(" "+long+" ", " "+short+" ")
}

var (
	packRe = regexp.MustCompile(`\b(?:collections?|omnibus|box ?sets?|boxed set|anthology|trilogy|tetralogy|` +
		`quartet|quintet|bundle|megapack|pack|complete (?:series|saga|works|novels|(?:audio ?)?books)|` +
		`all (?:audio ?)?books|\d+ (?:audio ?)?books|\d+ novels|books \d+)\b`)
	musicRe = regexp.MustCompile(`\b(?:soundtrack|ost|original score|motion picture|discography|album|ep|lp|vinyl|` +
		`remix(?:es)?|karaoke|greatest hits|instrumentals?|live at|concert|singles?|symphony|mixtape)\b`)
	videoRe = regexp.MustCompile(`\b(?:(?:480|576|720|1080|2160)[pi]|blu ?ray|(?:bd|br|dvd)rip|hdtv|[xh] ?26[45]|hevc)\b`)

	podcastRe    = regexp.MustCompile(`\b(?:podcasts?|episodes? \d+|ep \d+|s\d{1,2}e\d{1,3}|season \d+)\b`)
	courseRe     = regexp.MustCompile(`\b(?:courses?|lectures?|lessons? \d+|module \d+|masterclass|seminar|tutorials?|webinar|bootcamp)\b`)
	derivativeRe = regexp.MustCompile(`\b(?:summary|summaries|study guide|guide to|analysis|sampler?|preview|excerpts?|` +
		`companion|workbook|cliffsnotes|sparknotes|review|commentary|interview|parody|making of|trailer|teaser)\b`)
)

func cue(s string, drama bool) string {
	switch {
	case videoRe.MatchString(s):
		return ReasonVideo
	case musicRe.MatchString(s):
		return ReasonMusic
	case podcastRe.MatchString(s) && !drama:
		return ReasonPodcast
	case courseRe.MatchString(s):
		return ReasonCourse
	case derivativeRe.MatchString(s):
		return ReasonDerivative
	case packRe.MatchString(s):
		return ReasonMultiple
	}

	return ""
}

// otherKind looks for signs of video, music, podcasts, courses, packs and companion
// works in the text that this work does not explain.
func (v *view) otherKind() string {
	drama := isDramatic(v.o.in.Name, v.o.in.Title, v.o.in.Version)

	readings := []reading{v.name, v.title}
	for _, d := range v.o.folders {
		readings = append(readings, v.folders[d])
	}

	for _, r := range readings {
		for _, left := range append(slices.Clone(r.open), r.openNote...) {
			if reason := cue(left, drama); reason != "" {
				return reason
			}
		}
	}

	counts := map[string]int{}

	for _, r := range v.stems {
		if reason := cue(strings.Join(append(slices.Clone(r.open), r.openNote...), " "), drama); reason != "" {
			counts[reason]++
		}
	}

	for _, reason := range []string{ReasonMusic, ReasonPodcast, ReasonCourse, ReasonVideo} {
		if counts[reason]*2 >= max(1, len(v.stems)) {
			return reason
		}
	}

	return ""
}

// position checks the series and its volume. It reports an agreement only when
// both were observed.
func (v *view) position() (agree bool, reason string) {
	w, o := v.w, v.o

	known := func(series []string) bool {
		return slices.ContainsFunc(w.series, func(s []string) bool {
			return slices.Equal(s, series) || slices.Equal(s, coreSeries(strings.Join(series, " ")))
		})
	}

	seriesSeen := false

	if len(o.series) > 0 && len(w.series) > 0 {
		if !known(o.series) {
			return false, ReasonSeriesConflict
		}

		seriesSeen = true
	}

	volumes := map[string]bool{}
	if o.volume != "" {
		volumes[o.volume] = true
	}

	readings := []reading{v.name, v.title}
	ranges := slices.Concat(o.name.ranges, o.title.ranges)

	for _, d := range o.folders {
		readings = append(readings, v.folders[d])
		ranges = append(ranges, o.folderText[d].ranges...)
	}

	for _, r := range v.stems {
		if !r.chapter { // "Book 1 - Chapter 2" divides one novel
			readings = append(readings, r)
		}
	}

	for _, r := range readings {
		for _, p := range r.pieces {
			switch p.kind {
			case pieceVolume:
				volumes[p.value] = true
			case pieceRange:
				ranges = append(ranges, p.value)
			case pieceSeries:
				seriesSeen = true

				if _, n, ok := strings.Cut(p.value, "\x00"); ok {
					volumes[n] = true
				}
			}
		}
	}

	for _, r := range readings[:2+len(o.folders)] {
		for _, open := range r.open {
			if name, n := foreignSeries(open, false); name != "" && len(w.series) > 0 {
				return false, ReasonSeriesConflict
			} else if n != "" {
				volumes[n] = true
			}
		}

		for _, open := range r.openNote {
			if name, n := foreignSeries(open, true); name != "" && len(w.series) > 0 {
				return false, ReasonSeriesConflict
			} else if n != "" {
				volumes[n] = true
			}
		}
	}

	for _, r := range ranges {
		a, b, _ := strings.Cut(r, "-")
		inTitle := slices.ContainsFunc(w.titles, func(t []string) bool {
			return containsPhrase(strings.Join(t, " "), a+" "+b)
		})

		if !w.volumes[r] && !inTitle {
			return false, ReasonMultiple
		}

		// An omnibus range replaces the single numbers read inside it.
		delete(volumes, a)
		delete(volumes, b)

		if w.volumes[r] {
			volumes[r] = true
		}
	}

	if len(volumes) > 1 {
		return false, ReasonMultiple
	}

	for n := range volumes {
		if len(w.volumes) > 0 && !w.volumes[n] {
			return false, ReasonVolumeConflict
		}

		agree = seriesSeen && w.volumes[n]
	}

	return agree, ""
}

// openText returns unexplained text that could name another work or person.
// A numbered series that the catalogue does not know is no contradiction.
func (v *view) openText(r reading) []string {
	var out []string

	for _, open := range r.open {
		name, _ := foreignSeries(open, false)
		usesTitle := slices.ContainsFunc(v.w.titles, func(t []string) bool {
			return strings.Contains(" "+name+" ", " "+strings.Join(t, " ")+" ")
		})

		if name == "" || len(v.w.series) > 0 || usesTitle {
			out = append(out, open)
		} else {
			v.medium = true
		}
	}

	return out
}

// otherBooks reports files that look like separate books instead of chapters.
func (v *view) otherBooks() string {
	stemTitled, unexplained, containers, sequels := false, 0, 0, 0
	selfTitled := slices.ContainsFunc(v.w.series, func(s []string) bool {
		return slices.ContainsFunc(v.w.titles, func(t []string) bool { return slices.Equal(s, t) })
	})

	for _, r := range v.stems {
		stemTitled = stemTitled || (r.titled() && !r.chapter)
	}

	for i, r := range v.stems {
		if v.o.files[i].container && r.numberedTitle {
			sequels++
		}

		if r.titled() || r.chapter || len(v.openText(r)) == 0 {
			continue
		}

		if v.o.files[i].container {
			containers++
		}

		numbered := slices.ContainsFunc(v.o.stems[i].segments, func(s segment) bool {
			return slices.ContainsFunc(s.words, func(w string) bool { return bareNumber(w) != "" })
		})

		if stemTitled || (r.has(pieceAuthor) && !numbered) {
			unexplained++
		}
	}

	switch {
	case containers > 1 || (selfTitled && sequels > 1) || (unexplained > 0 && len(v.stems) > 1):
		return ReasonMultiple
	case len(v.stems) == 1 && !v.stems[0].chapter && len(v.openText(v.stems[0])) > 0:
		return ReasonTitleConflict
	}

	return ""
}

// judge returns why the work is not proven, or an empty string.
func (v *view) judge(anyIdentified bool) string {
	o := v.o
	nameOpen, titleOpen := v.openText(v.name), v.openText(v.title)

	byName := v.name.titled() && len(nameOpen) == 0 && !o.name.cut
	byField := v.title.titled() && len(titleOpen) == 0 && !o.title.cut
	byFiles := len(o.files) > 0 && !o.in.Truncated
	someFiles := false

	for i := range o.files {
		plain := len(v.stems[i].open) == 0 && len(o.files[i].folders) == 0
		byFiles = byFiles && (v.owned[i] || plain)
		someFiles = someFiles || v.owned[i]
	}

	byFiles = byFiles && someFiles

	if (anyIdentified && !v.identified) || v.workIDClash() {
		return ReasonIDConflict
	}

	relevant := v.identified || v.name.titled() || v.title.titled() || someFiles
	if !relevant {
		if v.name.has(pieceShortTitle) || v.title.has(pieceShortTitle) {
			return ReasonTitlePartial
		}

		return ReasonTitleUnproved
	}

	if reason := v.otherKind(); reason != "" {
		return reason
	}

	agree, reason := v.position()
	if reason != "" {
		return reason
	}

	// "Title, Volume 2" is not the title alone unless the catalogue says so.
	if !v.identified && len(v.w.volumes) == 0 && (v.name.laterVolume || v.title.laterVolume) {
		return ReasonVolumeConflict
	}

	if v.authorClash {
		return ReasonAuthorConflict
	}

	// Initials and a one-word title together leave too many books possible.
	hasAuthor := v.authorExact || v.authorVariant || (v.authorInitial && v.longTitle())

	// Text that stays unexplained may be another title or another author.
	if v.identified {
		named := v.name.titled() || v.name.has(pieceShortTitle)
		if (len(nameOpen) > 0 && !named) ||
			(len(titleOpen) > 0 && !v.title.titled() && !v.title.has(pieceShortTitle)) {
			return ReasonIDConflict
		}

		v.medium = v.medium || len(nameOpen) > 0 || len(titleOpen) > 0
	} else if len(nameOpen) > 0 || len(titleOpen) > 0 {
		if !hasAuthor {
			return ReasonAuthorUnproved
		}

		return ReasonTitleConflict
	}

	if v.elsewhere {
		return ReasonTitleConflict
	}

	for _, d := range o.folders {
		if len(v.openText(v.folders[d])) > 0 {
			return ReasonMultiple
		}
	}

	if reason := v.otherBooks(); reason != "" {
		return reason
	}

	if !v.identified {
		if o.title.segments != nil && !byField {
			return ReasonTitleConflict
		}

		if !byName && !byField && !byFiles {
			if o.name.cut || o.in.Truncated {
				return ReasonTruncated
			}

			return ReasonTitleUnproved
		}

		// Title, series and position together, or title and reader, identify a
		// work whose author was not written. Both need fully explained text. A
		// person and a title without any sign of speech may also be a song.
		if !hasAuthor {
			if !agree && (!o.speech || !v.readerAgrees()) || len(v.name.openNote)+len(v.title.openNote) > 0 {
				return ReasonAuthorUnproved
			}

			v.medium = true
		}
	}

	// An unknown bracket of several words may qualify the title.
	v.medium = v.medium || (!v.identified && !v.authorExact) || !o.speech ||
		slices.ContainsFunc(slices.Concat(v.name.openNote, v.title.openNote), func(note string) bool {
			return strings.Contains(note, " ")
		})

	for _, e := range []struct {
		on   bool
		name string
	}{
		{v.identified, "identifier"}, {byField, "title:field"}, {byName, "title:name"}, {byFiles, "title:path"},
		{agree, "series_position"}, {!hasAuthor && v.readerAgrees(), "reader"},
	} {
		if e.on {
			v.evidence = append(v.evidence, e.name)
		}
	}

	if hasAuthor {
		v.evidence = append(v.evidence, v.authorFrom...)
	}

	return ""
}

// readings returns every reading of the input.
func (v *view) readings() []reading {
	out := []reading{v.name, v.title}
	for _, d := range v.o.folders {
		out = append(out, v.folders[d])
	}

	return append(out, v.stems...)
}

func (v *view) longTitle() bool {
	return slices.ContainsFunc(v.readings(), func(r reading) bool {
		title, _ := r.title()
		return distinctive(strings.Fields(title))
	})
}

// workIDClash reports an observed work identifier that contradicts this work.
func (v *view) workIDClash() bool {
	known, same, seen := false, false, false

	for id := range v.w.ids {
		known = known || id[0] == "ol_work"
	}

	for id := range v.o.ids {
		if id[0] == "ol_work" {
			seen = true
			same = same || v.w.ids[id]
		}
	}

	return known && seen && !same
}

// namesOtherWork reports an observed identifier that the candidates know from
// other works only. Even an ebook's number, which proves no audio, shows that.
func (v *view) namesOtherWork() bool {
	for id := range v.o.allIDs {
		h := v.known.holders[id]
		if h != nil && v.w.id != "" && !h.unfiled && len(h.works) > 0 && !h.works[v.w.id] {
			return true
		}
	}

	return false
}

func (v *view) readerAgrees() bool {
	readers, sure := v.readers()
	for _, n := range readers {
		if bestPerson(n, v.w.narrators) < variantName {
			return false
		}
	}

	return len(sure) > 0
}

// preferSpecific drops a work whose title is only part of a longer proven
// title, then uses an agreeing series position to separate equal titles.
func preferSpecific(views []*view) []*view {
	longest := func(v *view) (string, bool) {
		if v.title.titled() {
			return v.title.title()
		}

		return v.name.title()
	}

	out := slices.DeleteFunc(slices.Clone(views), func(v *view) bool {
		mine, _ := longest(v)

		return slices.ContainsFunc(views, func(other *view) bool {
			theirs, plain := longest(other)
			return mine != "" && plain && containsPhrase(theirs, mine)
		})
	})

	var positioned []*view

	for _, v := range out {
		if slices.Contains(v.evidence, "series_position") {
			positioned = append(positioned, v)
		}
	}

	if len(positioned) == 1 {
		return positioned
	}

	return out
}

// notesOther reports a bracket that holds the title of another candidate by
// the same author: "Ashfall [Ashfall Rising]".
func (v *view) notesOther(views []*view) bool {
	for _, note := range slices.Concat(v.name.openNote, v.title.openNote) {
		for _, other := range views {
			if other == v || !other.credited() {
				continue
			}

			if slices.ContainsFunc(other.w.titles, func(t []string) bool {
				return strings.Contains(" "+note+" ", " "+strings.Join(t, " ")+" ")
			}) {
				return true
			}
		}
	}

	return false
}

// titleCouldContinue reports that a cut-off text may have ended inside the
// longer title of another candidate by the same author.
func (v *view) titleCouldContinue(views []*view) bool {
	ends := func(t text, r reading) bool {
		return r.titled() && r.pieces[len(r.pieces)-1].kind == pieceTitle &&
			r.pieces[len(r.pieces)-1].end == r.words
	}

	if (v.name.titled() && !ends(v.o.name, v.name)) || (v.title.titled() && !ends(v.o.title, v.title)) {
		return false
	}

	for _, other := range views {
		if other == v || !other.credited() {
			continue
		}

		for _, long := range other.w.titles {
			for _, short := range v.w.titles {
				if len(long) > len(short) && slices.Equal(long[:len(short)], short) {
					return true
				}
			}
		}
	}

	return false
}

// --- partial titles --------------------------------------------------------

// titlePart is a complete title inside a longer one: both halves of "A; or, B"
// and of "A = B", and the first part of "A: Subtitle".
type titlePart struct {
	words     []string
	alternate bool
}

var (
	alternateRe   = regexp.MustCompile(`(?i);\s*(?:or|oder|ou)\b[,:]?\s+|[.,]\s*(?:or|oder|ou)\s*,\s*|\s=\s`)
	functionWords = set("the a an of and or in on at to for from with by my his her its der die das ein eine und " +
		"le la les un une et de du des el los las y il lo i")

	// essentialWords in a subtitle say that it is another text than the title
	// alone: a part, a sequel, a selection, another form or a book about it.
	essentialWords = set(
		"abridgement abridgment condensed shortened adaptation adapted retold retelling translation translated " +
			"version edition revised expanded annotated illustrated graphic screenplay script play plays drama opera " +
			"musical novelization novelisation companion guide handbook workbook notes summary analysis commentary " +
			"criticism review introduction excerpts extracts sampler selection selections selected collected complete " +
			"collection anthology omnibus treasury stories tales poems essays letters lectures reader reading readings " +
			"novella novellas sequel prequel continuation continued return returns beginning further more next last " +
			"final new another second third fourth fifth two three four five ii iii iv vi vii viii ix " +
			"children childrens kids teacher teachers student students parody unauthorized unauthorised by " +
			"horspiel bearbeitung ubersetzung nacherzahlt erzahlungen geschichten gedichte",
	)
)

// describing words mark a short subtitle as a remark about the same text.
var describing = set("memoir biography autobiography history thriller mystery romance")

// descriptive subtitles may be left out. A short one without a describing word
// is refused, since "Ashfall: Cinders" is normally a book of its own.
func descriptive(sub []string) bool {
	return !essential(sub) && (len(sub) > 3 || slices.ContainsFunc(sub, func(w string) bool { return describing[w] }))
}

func essential(ws []string) bool {
	return slices.ContainsFunc(ws, func(w string) bool {
		return essentialWords[w] || markNames[w] != "" || volumeMarks[w] || isTag(w)
	})
}

// distinctive titles have two words that carry a meaning.
func distinctive(title []string) bool {
	n := 0

	for _, w := range title {
		if !functionWords[w] {
			n++
		}
	}

	return n > 1
}

func titleParts(title string) []titlePart {
	halves := alternateRe.Split(title, -1)
	alternate := len(halves) > 1

	if !alternate {
		main, sub, ok := strings.Cut(title, ": ")
		if !ok || !descriptive(words(sub)) {
			return nil
		}

		halves = []string{main}
	} else if essential(words(title)) {
		return nil
	}

	var out []titlePart

	for _, h := range halves {
		if w := withoutArticle(words(h)); distinctive(w) {
			out = append(out, titlePart{words: w, alternate: alternate})
		}
	}

	return out
}

func hasPhrase(list [][]string, p []string) bool {
	return slices.ContainsFunc(list, func(q []string) bool { return slices.Equal(p, q) })
}

// loosened returns a copy of the work that also answers to parts of its
// titles and, after an observed colon, to an unknown subtitle. It returns nil
// when that changes nothing.
func (w *work) loosened(subtitles, colon bool) *work {
	c := *w
	c.titles, c.spelled, c.addsSubtitle = slices.Clone(w.titles), slices.Clone(w.spelled), subtitles && colon

	for _, p := range w.parts {
		if p.alternate != subtitles {
			c.addTitle(p.words)
		}
	}

	if !c.addsSubtitle && len(c.titles) == len(w.titles) {
		return nil
	}

	return &c
}

// takesSubtitle reports that an unknown subtitle may follow this title. One
// that the work knows with another subtitle may not.
func (w *work) takesSubtitle(title []string, sub string) bool {
	return distinctive(title) && descriptive(strings.Fields(sub)) &&
		!slices.ContainsFunc(w.titles, func(t []string) bool {
			return len(t) > len(title) && slices.Equal(t[:len(title)], title)
		})
}

// byPartialTitle runs after every complete title failed. An alternate title
// needs its author; a title whose subtitle is missing on one side also needs
// the reader or the series position. Anything unexplained refuses.
func (o *observation) byPartialTitle(works []*work, known *registry) *view {
	if o.in.Truncated || o.name.cut || o.title.cut {
		return nil
	}

	colon := slices.ContainsFunc(slices.Concat(o.name.segments, o.title.segments), func(s segment) bool {
		return len(s.colons) > 0
	})

	for _, subtitles := range []bool{false, true} {
		loose, changed := slices.Clone(works), false

		for i, w := range works {
			if c := w.loosened(subtitles, colon); c != nil {
				loose[i], changed = c, true
			}
		}

		if !changed {
			continue
		}

		var views []*view

		base := map[*view]*work{}

		for i, w := range loose {
			v := o.view(w)
			v.known, base[v] = known, works[i]
			views = append(views, v)
		}

		if o.assignFiles(views) {
			return nil
		}

		var proved []*view

		for _, v := range views {
			if v.judge(false) == "" && v.partialHolds(base, views, subtitles) {
				proved = append(proved, v)
			}
		}

		if len(proved) > 1 || (len(proved) == 1 && proved[0].namesOtherWork()) {
			return nil
		}

		if len(proved) == 1 {
			proved[0].medium = true
			return proved[0]
		}
	}

	return nil
}

// partialHolds checks what judge accepts for a complete title only.
func (v *view) partialHolds(base map[*view]*work, views []*view, subtitles bool) bool {
	if !v.authorExact && (subtitles || !v.authorVariant) {
		return false
	}

	for _, r := range v.readings()[:2+len(v.o.folders)] {
		if len(r.openNote) > 0 {
			return false
		}
	}

	f := v.facts()
	if f.abridgements["abridged"] || f.drama || f.cast || f.partial || f.version != "" {
		return false
	}

	// An observed language must be one of the work, or it is a translation.
	for code := range f.languages {
		if !slices.ContainsFunc(v.w.entries, func(e cataloglab.Entry) bool { return languageOf(e.Language) == code }) {
			return false
		}
	}

	position := slices.Contains(v.evidence, "series_position")
	if subtitles && !position && (!v.readerAgrees() || len(v.w.volumes) > 0) {
		return false
	}

	used := false

	for _, r := range v.readings() {
		for _, p := range r.pieces {
			title := strings.Fields(p.value)
			if p.kind != pieceTitle || (p.subtitle == "" && hasPhrase(base[v].titles, title)) {
				continue
			}

			used = true

			if v.w.namesSeries(title) || v.rivals(title, p.subtitle, base, views) {
				return false
			}
		}
	}

	return used
}

// namesSeries reports a title that is rather the name of the work's series.
func (w *work) namesSeries(title []string) bool {
	return hasPhrase(w.series, title) || hasPhrase(w.series, coreSeries(strings.Join(title, " ")))
}

// rivals reports another candidate, perhaps by the same author, whose title
// contains the partial title or is contained in the subtitle.
func (v *view) rivals(title []string, subtitle string, base map[*view]*work, views []*view) bool {
	name := " " + strings.Join(title, " ") + " "

	for _, other := range views {
		if other == v {
			continue
		}

		same := len(other.w.authors) == 0 || slices.ContainsFunc(other.w.authors, func(a []string) bool {
			g, _ := bestAuthor(a, v.w.authors)
			return g > differentPerson
		})

		if same && slices.ContainsFunc(base[other].titles, func(t []string) bool {
			theirs := " " + strings.Join(t, " ") + " "
			return strings.Contains(theirs, name) || strings.Contains(" "+subtitle+" ", theirs)
		}) {
			return true
		}
	}

	return false
}

func (v *view) result() cataloglab.Result {
	r := cataloglab.Result{Category: Category, WorkID: v.w.id, Confidence: High, Evidence: v.evidence}

	creators := map[string]bool{}
	for _, e := range v.w.entries {
		if e.CreatorID != "" {
			creators[e.CreatorID] = true
			r.CreatorID = e.CreatorID
		}
	}

	if len(creators) > 1 {
		r.CreatorID = ""
	}

	edition, evidence, sure, reason := v.edition()
	if edition == "" && r.WorkID == "" {
		return cataloglab.Result{Category: Category, Confidence: None, Reason: reason}
	}

	r.EditionID, r.Reason = edition, reason
	r.Evidence = append(r.Evidence, evidence...)

	if v.medium || v.o.in.Truncated || !v.o.in.Complete || (edition != "" && !sure) {
		r.Confidence = Medium
	}

	return r
}
