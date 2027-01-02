//go:build cataloglab

package music

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

var (
	audioExt = words(`flac mp3 m4a aac ogg oga opus wav wma ape alac aiff aif wv tta tak dsf dff mpc mka`)
	sideExt  = words(`jpg jpeg png gif webp bmp tif tiff pdf cue log m3u m3u8 pls nfo txt md5 sfv ffp accurip lrc xml json db ini`)
	// These payloads stay refused, so their contents never support a match.
	refusedExt = words(`zip rar 7z tar gz tgz bz2 xz zst iso img bin cab arj lzh
		exe msi com scr bat cmd ps1 vbs vbe js jse wsf hta jar apk dmg pkg app deb rpm appimage dll sh py pl
		lnk url desktop webloc pif reg`)
)

// Larger observations are not one ordinary album name or folder.
const (
	maxTracks   = 500
	maxName     = 1024
	maxSegments = 12
)

// claim is one possible reading of a name: a credited artist and a title.
type claim struct {
	artist, title string
	key           titleKey
	years         set
	// needYear marks a title shortened by an unbracketed year. It counts only
	// when that year agrees with the catalogue.
	needYear bool
	// weak marks a title cut at a word that may belong to it, or a boundary
	// that nobody wrote. It counts only when one more detail agrees.
	weak bool
	// implied marks that unwritten boundary. It can support an entry, and says
	// nothing about the artist when it fits none.
	implied bool
	// label and number were cut from the title, so the entry has to have them.
	label  set
	number string
	// source is the name or folder that was read, and 0 for a file name. parent
	// marks an artist taken from the folder above it.
	source int
	parent bool
}

// titleKey is a normalised title with its explicit wording.
type titleKey struct {
	core, folded  string
	work, edition set
	guests        set
}

func newTitleKey(title string) titleKey {
	k := titleKey{core: core(title)}
	k.folded = fold(k.core)
	k.work, k.edition = qualifiers(title)
	_, k.guests = splitFeat(title)
	return k
}

func (k titleKey) matches(catalogue titleKey) bool {
	return k.core != "" && (k.core == catalogue.core || isASCII(k.core) && k.core == catalogue.folded)
}

func titleKeys(titles []string) []titleKey {
	out := make([]titleKey, len(titles))
	for i, t := range titles {
		out[i] = newTitleKey(t)
	}
	return out
}

// track holds alternative readings of one observed track title.
type track struct{ titles []titleKey }

type observation struct {
	unread              bool
	ids                 map[string]set
	recordings          []string
	claims              []claim
	sources             int      // names and folders behind the claims
	nameText            []string // Name and album folders
	groups              []string // their bracketed parts, and notes
	notes               []string // delimited parts that say what a bracket would
	years               set
	editionYears        set // the year of a remaster or reissue
	tracks              []track
	trackCount          int // 0 is unknown
	singleFile          bool
	pack                bool // files of several albums
	discs               int
	media               set
	barcodes            set
	catalog             set
	labelled            map[string]set // numbers that came with a label
	softCatalog         bool           // read from a name, not from a field
	refused, otherMedia bool
}

func idValue(kind, v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if kind == "barcode" {
		return barcodeKey(v)
	}
	v = strings.TrimRight(v, "/")
	if strings.Contains(v, "musicbrainz.org/") {
		v = v[strings.LastIndexByte(v, '/')+1:]
	}
	return v
}

func idKind(k string) string { return cataloglab.IDKind(k) }

func typedIDs(ids []cataloglab.ID) map[string]set {
	out := map[string]set{}
	for _, id := range ids {
		k := idKind(id.Kind)
		if v := idValue(k, id.Value); v != "" {
			if out[k] == nil {
				out[k] = set{}
			}
			out[k].add(v)
		}
	}
	return out
}

func extension(name string) string {
	return strings.ToLower(strings.TrimPrefix(path.Ext(strings.TrimRight(name, " .")), "."))
}

var (
	discDirRE = regexp.MustCompile(`^(?:cd|disc|disk|lp|vinyl|side|dvd)\s*(\d{1,2}|[a-h])\b`)
	discNumRE = regexp.MustCompile(`\b(\d{1,2})(?:(?: ?x ?)?(?:cds?|lps?|discs?)| (?:cds|lps|discs))\b`)
	sideDirRE = regexp.MustCompile(`^(?:bonus|extras?|flac|mp3|lossless)\b`)
	dashRE    = regexp.MustCompile(`\s+[-–—]+\s+|\s+[–—]|[–—]\s+`)
	numberRE  = regexp.MustCompile(`^(?:\d{1,2}\s*[-.]\s*)?(?:\d{1,3}|[a-dA-D]\d{1,2})\s*(?:[-.)\]]\s*|\s+)`)
	genericRE = regexp.MustCompile(`^(?:(?:audio ?)?track ?)?\d{0,2}$`)
	packRE    = regexp.MustCompile(`\b(?:discography|complete (?:albums|works|studio albums)|studio albums|\d+ albums)\b`)
	yearSpan  = regexp.MustCompile(`\b(?:19|20)\d\d\s*[-–—]\s*(?:19|20)\d\d\b`)
)

func observe(in cataloglab.Input) observation {
	o := observation{
		ids: typedIDs(in.IDs), years: set{}, editionYears: years(in.Version), media: media(in.Format + " " + in.Version),
		barcodes: set{}, catalog: catalogKeys(in.CatalogNumber), labelled: map[string]set{}, discs: in.Discs,
	}
	if b := o.ids["barcode"]; b != nil {
		o.barcodes.addAll(b)
	}
	for _, id := range in.IDs {
		if idKind(id.Kind) == "mb_recording" {
			if v := idValue("mb_recording", id.Value); v != "" {
				o.recordings = append(o.recordings, v)
			}
		}
	}

	name, fileName := strings.TrimSpace(in.Name), false
	if audioExt.has(extension(name)) {
		name = strings.TrimSuffix(name, path.Ext(name))
		o.singleFile = len(in.Files) == 0
		fileName = true
	}
	if refusedExt.has(extension(name)) {
		o.refused = true
	}
	if name != "" {
		o.nameText = append(o.nameText, name)
		claims := o.readName(name)
		if !fileName {
			o.sources++
			claims = from(o.sources, claims)
		}
		o.claims = append(o.claims, claims...)
	}
	o.observeFiles(in)

	said := append([]string{}, o.notes...)
	for _, n := range o.nameText {
		said = append(said, groups(n)...)
		if o.discs == 0 {
			if m := discNumRE.FindStringSubmatch(fold(key(n))); m != nil {
				o.discs, _ = strconv.Atoi(m[1])
			}
		}
	}
	for _, g := range said {
		o.observeNote(in, g)
	}
	if len(in.Date) >= 4 {
		o.years.add(in.Date[:4])
	}
	if len(in.Tracks) > 0 {
		o.tracks, o.trackCount = nil, len(in.Tracks)
		for _, t := range in.Tracks {
			if genericRE.MatchString(key(t)) {
				o.tracks = append(o.tracks, track{})
			} else {
				o.tracks = append(o.tracks, track{[]titleKey{newTitleKey(t)}})
			}
		}
	}
	return o
}

func from(source int, claims []claim) []claim {
	for i := range claims {
		claims[i].source = source
	}
	return claims
}

func (o *observation) observeNote(in cataloglab.Input, g string) {
	o.groups = append(o.groups, g)
	o.years.addAll(years(g))
	if _, ed := qualifiers(g); len(ed) > 0 {
		o.editionYears.addAll(years(g))
	}
	if validGTIN(g) && len(o.ids["barcode"]) == 0 {
		o.barcodes.add(barcodeKey(g))
	}
	if len(media(in.Format+" "+in.Version)) == 0 {
		o.media.addAll(media(g))
	}
	if in.CatalogNumber != "" {
		return
	}
	n, _ := readNote(g)
	for _, x := range n.numbers {
		o.softCatalog = true
		for k := range catalogKeys(x.number) {
			if x.label == "" {
				o.catalog.add(k)
				continue
			}
			if o.labelled[k] == nil {
				o.labelled[k] = set{}
			}
			o.labelled[k].add(x.label)
		}
	}
}

func (o *observation) observeFiles(in cataloglab.Input) {
	var audio, sheets, maxDisc int
	formats, albums := set{}, set{}
	dirs := map[string][2]string{} // album folder key -> raw folder, parent
	var tracks []track
	for _, f := range in.Files {
		p := strings.ReplaceAll(f.Path, `\`, "/")
		ext := extension(p)
		switch {
		case refusedExt.has(ext):
			o.refused = true
			continue
		case ext == "cue":
			sheets++
			continue
		case sideExt.has(ext):
			continue
		case !audioExt.has(ext):
			o.otherMedia = true
			continue
		}
		audio++
		formats.add(ext)
		if audio > maxTracks {
			continue
		}
		parts := strings.Split(strings.Trim(p, "/"), "/")
		base := parts[len(parts)-1]
		tracks = append(tracks, readTrack(strings.TrimSuffix(base, path.Ext(base))))
		folders := parts[:len(parts)-1]
		for len(folders) > 0 {
			k := key(folders[len(folders)-1])
			if m := discDirRE.FindStringSubmatch(k); m != nil {
				n, err := strconv.Atoi(m[1])
				if err == nil && n > maxDisc {
					maxDisc = n
				}
			} else if !sideDirRE.MatchString(k) && !allTech(k) {
				break
			}
			folders = folders[:len(folders)-1]
		}
		if len(folders) == 0 {
			continue
		}
		dir, parent := folders[len(folders)-1], ""
		if len(folders) > 1 {
			parent = folders[len(folders)-2]
		}
		albums.add(core(dir))
		dirs[parent+"/"+dir] = [2]string{dir, parent}
	}
	if audio == 0 {
		o.otherMedia = o.otherMedia || len(in.Files) > 0 && in.Complete
		return
	}
	o.otherMedia = false
	o.pack = len(albums) > 1 || audio > maxTracks
	o.singleFile = audio == 1 && sheets == 0
	// A disc image or a folder with two encodings does not show a track count.
	if len(formats) == 1 && (sheets == 0 || audio > sheets) && audio <= maxTracks {
		o.tracks, o.trackCount = tracks, audio
	}
	if o.discs == 0 && in.Complete && !in.Truncated {
		o.discs = maxDisc
	}
	if o.pack {
		return
	}
	keys := set{}
	for k := range dirs {
		keys.add(k)
	}
	for _, k := range keys.sorted() {
		dir, parent := dirs[k][0], dirs[k][1]
		src := 1
		if dir != strings.TrimSpace(in.Name) || o.sources == 0 {
			o.sources++
			src = o.sources
		}
		if dir != strings.TrimSpace(in.Name) {
			o.nameText = append(o.nameText, dir)
			o.claims = append(o.claims, from(src, o.readName(dir))...)
		}
		if parent == "" {
			continue
		}
		for _, c := range from(src, o.readName(dir)) {
			if c.artist == "" {
				c.artist, c.parent = parent, true
				o.claims = append(o.claims, c)
			}
		}
	}
}

// codecTag is a release group written after the encoding: "FLAC-GROUP".
var codecTag = regexp.MustCompile(`(?i)^(.*(?:^|[^\pL\d])(?:flac|mp3(?:[ ._]320)?|aac|m4a|alac|\d+ ?kbps|\d+ ?bit|[\d.]+ ?khz)[\])}]*) ?-([\pL\d_]*\pL[\pL\d_]*)$`)

// halfDash is a hyphen with a space on one side only.
var halfDash = regexp.MustCompile(`\s+-+\s*|-+\s+`)

// readName lists every supported reading. The catalogue decides which one is
// real, and two readings that fit different works cancel each other out.
func (o *observation) readName(name string) []claim {
	if len(name) > maxName {
		o.unread = true
		return nil
	}
	tagged := false
	if m := codecTag.FindStringSubmatch(name); m != nil && !informative(m[2]) {
		name, tagged = m[1], true
	}
	spaced := strings.Contains(name, " ")
	name = strings.ReplaceAll(name, "_", " ")
	if !spaced {
		name = strings.ReplaceAll(name, ".", " ")
	}
	r := reader{o: o, spaced: spaced, tagged: tagged, years: set{}, plain: set{}, labels: set{}, seen: set{}}
	r.scene = !spaced && strings.Contains(name, "-") && !strings.Contains(name, " - ")

	// Square and curly groups are release notes. They are read separately as
	// qualifiers. Round groups may belong to the title.
	cut := map[string]int{}
	for _, g := range groupRE.FindAllString(name, -1) {
		if _, ok := cut[g]; !ok {
			cut[g] = r.group(g)
		}
	}
	last := ""
	for level := cutAlways; level < cutNever; level++ {
		text := strings.TrimSpace(groupRE.ReplaceAllStringFunc(name, func(g string) string {
			if cut[g] <= level {
				return " "
			}
			return "(" + g[1:len(g)-1] + ")"
		}))
		if level > cutAlways && text == last {
			continue
		}
		if last = text; level == cutIfLabel {
			r.label = r.labels
		}
		r.segments(text)
	}
	for i := range r.out {
		r.out[i].key = newTitleKey(r.out[i].title)
	}
	return r.out
}

// A bracketed group is cut from the title in every reading, in some or in none.
const (
	cutAlways   = iota
	cutAsNumber // it looks like a catalogue number, and may still be a title
	cutIfLabel  // only for an entry that has the label it names
	cutNever
)

// reader collects the readings of one name.
type reader struct {
	o                     *observation
	spaced, scene, tagged bool
	years                 set // bracketed years
	plain                 set // those without edition wording: the release year
	labels                set // labels that bracketed notes name
	label                 set // labels that this reading depends on
	seen                  set
	out                   []claim
}

func (r *reader) group(g string) int {
	inner := g[1 : len(g)-1]
	k := key(inner)
	ys := years(k)
	rest := strings.Join(strings.Fields(yearRE.ReplaceAllString(k, " ")), " ")
	if len(ys) > 0 && (rest == "" || allTech(rest)) {
		r.years.addAll(ys)
		r.plain.addAll(ys)
		return cutAlways
	}
	// A guest or a part number changes what the title names.
	if featRE.MatchString(" "+inner) || partRE.MatchString(k) {
		return cutNever
	}
	if _, ed := qualifiers(inner); len(ed) == 0 {
		r.plain.addAll(ys)
	}
	if g[0] != '(' || allTech(k) {
		r.years.addAll(ys)
		return cutAlways
	}
	n, ok := readNote(inner)
	switch {
	case catalogRE.MatchString(inner), ok && n.label == "":
		return cutAsNumber
	case ok:
		r.labels.add(n.label)
		return cutIfLabel
	}
	return cutNever
}

// informative says whether a trailing tag describes the release, so it cannot
// be dropped as the name of a release group.
func informative(tag string) bool {
	k := key(tag)
	return hasMeaning(k) || allTech(k) || partRE.MatchString(k)
}

var sceneNote = words(`PROPER REPACK RERIP READNFO DIRFIX NFOFIX`)

func (r *reader) segments(text string) {
	raw := dashRE.Split(text, -1)
	if r.scene {
		raw = strings.Split(text, "-")
	}
	segs := trimmed(raw)
	if n := len(segs); r.scene && !r.tagged && n >= 4 && !informative(segs[n-1]) {
		if prev := key(segs[n-2]); yearOnlyRE.MatchString(prev) || packaging(prev) {
			segs = segs[:n-1] // release group tag
		}
	}
	var kept []string
	weak, named := false, 0
	for i, s := range segs {
		k := key(s)
		if i > 0 && len(segs) > 2 && (allTech(k) || r.scene && sceneNote.has(s)) {
			weak = weak || allTech(k) && !packaging(k)
			if named > 1 && packaging(k) {
				r.o.notes = append(r.o.notes, s)
			}
			continue
		}
		kept = append(kept, s)
		if yearOnlyRE.MatchString(k) {
			continue
		}
		// Wording after an artist and a title says what a bracket would.
		work, edition := qualifiers(s)
		n, ok := readNote(s)
		if named > 1 && len(edition) > 0 && len(work) == 0 && residue(s) == "" || ok && len(n.numbers) > 0 {
			r.o.notes = append(r.o.notes, s)
		}
		r.o.editionYears.addAll(editionYears(s))
		named++
	}
	if len(kept) > maxSegments {
		r.o.unread = true
		return
	}
	r.readings(kept, claim{weak: weak})
	if len(kept) < len(segs) && len(segs) <= maxSegments {
		r.readings(segs, claim{}) // a dropped word may be the title itself
	}
	if len(segs) == 1 && !r.scene {
		if half := trimmed(halfDash.Split(text, -1)); len(half) > 1 && len(half) <= maxSegments {
			r.readings(half, claim{weak: true, implied: true})
		}
	}
	if !r.spaced && (r.scene || len(segs) == 1) {
		r.boundaries(text)
	}
}

func trimmed(raw []string) []string {
	var out []string
	for _, s := range raw {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

var (
	headYear = regexp.MustCompile(`^((?:19|20)\d\d)[.,:]?\s+(\S.*)$`)
	tailYear = regexp.MustCompile(`^(.*\S)\s+((?:19|20)\d\d)$`)
)

// readings reads delimited segments as they are, and again without a year or a
// catalogue number.
func (r *reader) readings(segs []string, base claim) {
	base.years, base.label = r.years, r.label
	r.emit(segs, base)
	without := func(i int, s ...string) []string {
		return append(append(append([]string{}, segs[:i]...), s...), segs[i+1:]...)
	}
	for i, s := range segs {
		c := base
		if k := key(s); yearOnlyRE.MatchString(k) {
			c.years = set{k: {}}
			c.years.addAll(r.years)
			r.emit(without(i), c)
			continue
		}
		c.needYear = true
		if m := headYear.FindStringSubmatch(s); m != nil && r.releaseYear(m[1]) {
			c.years = set{m[1]: {}}
			r.emit(without(i, m[2]), c)
		}
		if m := tailYear.FindStringSubmatch(s); m != nil && i == 0 && r.releaseYear(m[2]) {
			c.years = set{m[2]: {}}
			r.emit(without(i, m[1]), c)
		}
		if n, ok := readNote(s); ok && len(n.numbers) == 1 {
			c = base
			if n.label == "" {
				c.number = n.numbers[0].number
			} else {
				c.label = set{n.label: {}}
				c.label.addAll(r.label)
			}
			r.emit(without(i), c)
		}
	}
}

// releaseYear says whether an unbracketed year may be the release year. A
// different bracketed year already is, so this one belongs to the title.
func (r *reader) releaseYear(y string) bool { return len(r.plain) == 0 || r.plain.has(y) }

// emit tries every boundary between the artist and the title.
func (r *reader) emit(segs []string, c claim) {
	for i := range segs {
		c.artist = strings.Join(segs[:i], " ")
		title, marked := segs[i], segs[i]
		for _, s := range segs[i+1:] {
			title += " " + s
			// A segment of its own separates wording as brackets do.
			if w, e := qualifiers(s); len(w)+len(e) > 0 && residue(s) == "" && !strings.ContainsAny(s, "()") {
				s = "(" + s + ")"
			}
			marked += " " + s
		}
		for _, t := range []string{title, marked} {
			c.title = t
			for _, x := range r.shorten(c) {
				r.add(x)
			}
		}
	}
}

func (r *reader) add(c claim) {
	k := strings.Join([]string{c.artist, c.title, c.number, strings.Join(c.years.sorted(), " "),
		strings.Join(c.label.sorted(), "\x01"), fmt.Sprint(c.needYear, c.weak, c.implied)}, "\x00")
	if !r.seen.has(k) {
		r.seen.add(k)
		r.out = append(r.out, c)
	}
}

// shorten returns the title, and the same title without a trailing encoding
// and year. Each cut stays a separate reading.
func (r *reader) shorten(c claim) []claim {
	out := append([]claim{c}, encodings(c)...)
	for _, x := range out {
		m := tailYear.FindStringSubmatch(x.title)
		if m == nil || x.needYear || !r.releaseYear(m[2]) {
			continue
		}
		x.title, x.years, x.needYear = m[1], set{m[2]: {}}, true
		out = append(append(out, x), encodings(x)...)
	}
	return out
}

// maxTail bounds the words read as one trailing encoding.
const maxTail = 10

// encodings cuts trailing words only when they are clearly an encoding. A
// number next to the title stays unless it is part of a whole rate, and a cut
// that takes an ordinary word has to be confirmed.
func encodings(c claim) []claim {
	var out []claim
	at := len(c.title)
	for range maxTail {
		at = strings.LastIndexByte(c.title[:at], ' ')
		if at <= 0 {
			break
		}
		short, k := strings.TrimSpace(c.title[:at]), key(c.title[at:])
		if short == "" || !hasLetter(k) || !allTech(k) {
			continue
		}
		head, _, _ := strings.Cut(k, " ")
		rate, _, _ := strings.Cut(rates(k), " ")
		if !hasLetter(head) && !hasLetter(rate) && !loneRate.MatchString(k) {
			continue
		}
		x := c
		x.title = short
		x.weak = c.weak || !codecRE.MatchString(k) ||
			plainWords.has(head) && !strings.HasPrefix(k, "hi res") && !strings.HasPrefix(k, "digital media")
		out = append(out, x)
	}
	return out
}

// maxBoundary bounds the words of a name without a written boundary.
const maxBoundary = 16

// boundaries reads "Artist.Name.Title.2005.FLAC". Nothing marks where the
// artist ends, so an entry has to supply both names in full and one more detail
// has to agree. Hyphens may only occur in the encoding.
func (r *reader) boundaries(text string) {
	body, _, _ := strings.Cut(text, "-")
	body = strings.TrimSpace(body)
	c := claim{title: strings.TrimSpace(strings.ReplaceAll(text, "-", " ")), years: r.years, label: r.label, weak: true, implied: true}
	for _, x := range r.shorten(c) {
		w := strings.Fields(x.title)
		if len(x.title) > len(body) || len(w) > maxBoundary {
			continue
		}
		for i := 1; i < len(w); i++ {
			x.artist, x.title = strings.Join(w[:i], " "), strings.Join(w[i:], " ")
			r.add(x)
		}
	}
}

// readTrack reads "03 - Title", "1-03 Artist - Title" and scene file names.
func readTrack(stem string) track {
	scene := !strings.Contains(stem, " ") && strings.Contains(stem, "-")
	stem = strings.TrimSpace(strings.ReplaceAll(stem, "_", " "))
	parts := dashRE.Split(stem, -1)
	join := " - "
	if scene {
		parts, join = strings.Split(stem, "-"), "-"
	}
	var t track
	seen := set{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if k := core(s); genericRE.MatchString(k) || seen.has(k) {
			return
		}
		seen.add(core(s))
		t.titles = append(t.titles, newTitleKey(s))
	}
	for i := range parts {
		s := strings.Join(parts[i:], join)
		add(s)
		add(numberRE.ReplaceAllString(strings.TrimSpace(s), ""))
		if scene && len(parts) >= 4 && i < len(parts)-1 {
			add(strings.Join(parts[i:len(parts)-1], join))
		}
	}
	return t
}
