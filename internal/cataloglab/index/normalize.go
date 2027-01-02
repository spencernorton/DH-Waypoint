//go:build cataloglab

package index

import (
	"strings"
	"unicode"

	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
	"golang.org/x/text/unicode/norm"
)

const (
	// maxPhrase is the longest indexed phrase in tokens. A longer title is
	// indexed by its beginning, which finds more entries and never fewer.
	maxPhrase = 16
	maxText   = 8192 // bytes read from one observed string
)

var (
	articles = wordSet("a an the")
	// stopWords say nothing about which work a text names.
	stopWords = wordSet("a an the of and in on to for by with")
	// softWords surround a title without belonging to it. Every token with a
	// digit is soft too. They never remove a title, they only mark its edge.
	softWords = wordSet("a an the flac mp3 m4a m4b aac ogg opus wav alac wma epub azw3 mobi pdf audio " +
		"audiobook audiobooks ebook ebooks book books unabridged abridged retail cd cds vinyl lp web " +
		"digital lossless disc disk vol volume part chapter track edition deluxe expanded remaster " +
		"remastered reissue complete novel kbps")
	edgeWords  = wordSet("by feat ft featuring read narrated")
	anonymous  = wordSet("various variousartists va unknown unknownartist unknownauthor anonymous anon")
	letterForm = map[rune]string{
		'ß': "ss", 'æ': "ae", 'œ': "oe", 'ø': "o", 'đ': "d", 'ð': "d", 'þ': "th", 'ł': "l", 'ı': "i",
	}
	// unspaced scripts put no space between words, so each rune is a token.
	unspaced = []*unicode.RangeTable{
		unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar,
	}
)

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(s) {
		out[w] = true
	}
	return out
}

type span struct {
	start, end int
	edge       bool // punctuation that separates fields comes before it
}

// text holds folded tokens without spaces between them. Any run of tokens is
// then a substring, and "S.O.S." equals "SOS" at the same token boundaries.
type text struct {
	glued string
	at    []span
	cut   bool // not all of the input was read
}

func (t text) word(i int) string      { return t.glued[t.at[i].start:t.at[i].end] }
func (t text) phrase(i, j int) string { return t.glued[t.at[i].start:t.at[j].end] }
func (t text) from(i, j int) text     { return text{glued: t.glued, at: t.at[i:j]} }
func (t text) soft(i int) bool {
	w := t.word(i)
	return softWords[w] || strings.ContainsAny(w, "0123456789")
}
func (t text) significant(i int) bool { return !t.soft(i) && !stopWords[t.word(i)] }
func (t text) key() (string, bool) {
	if len(t.at) == 0 {
		return "", false
	}
	return t.phrase(0, min(len(t.at), maxPhrase)-1), true
}

func fold(s string) text {
	var t text
	if len(s) > maxText {
		s, t.cut = s[:maxText], true
	}
	var b strings.Builder
	b.Grow(len(s))
	open, edge := false, false
	start := func() {
		t.at = append(t.at, span{start: b.Len(), edge: edge})
		edge = false
	}
	closeToken := func() {
		if open {
			t.at[len(t.at)-1].end, open = b.Len(), false
		}
	}
	for _, r := range norm.NFKD.String(s) {
		r = unicode.ToLower(r)
		switch {
		case r == '\'' || r == '’' || r == '‘' || r == '`' || r == 'ʼ' || unicode.Is(unicode.Mn, r):
		case r == '&':
			closeToken()
			start()
			b.WriteString("and")
			open = true
			closeToken()
		case r != unicode.ReplacementChar && (unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)):
			single := r > 0x0dff && unicode.In(r, unspaced...)
			if single {
				closeToken()
			}
			if !open {
				start()
				open = true
			}
			if f, ok := letterForm[r]; ok {
				b.WriteString(f)
			} else {
				b.WriteRune(r)
			}
			if single {
				closeToken()
			}
		default:
			closeToken()
			edge = edge || strings.ContainsRune("-‐‑‒–—:;,/\\|()[]{}~\"“”•=", r)
		}
	}
	closeToken()
	t.glued = b.String()
	return t
}

// edges marks where a field can begin and end. Soft words next to a separator
// still leave the title alone: "[2019] Ashfall (MP3)".
func (t text) edges() (left, right []bool) {
	n := len(t.at)
	left, right = make([]bool, n), make([]bool, n)
	for i := range n {
		left[i] = i == 0 || t.at[i].edge || edgeWords[t.word(i-1)] || t.soft(i-1) && left[i-1]
	}
	for i := n - 1; i >= 0; i-- {
		right[i] = i == n-1 || t.at[i+1].edge || edgeWords[t.word(i+1)] || t.soft(i+1) && right[i+1]
	}
	return left, right
}

func withoutBrackets(s string) string {
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch r {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth = max(0, depth-1)
			b.WriteByte(' ')
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// titleForms returns the phrases that name a title: all of it, without
// brackets, before a subtitle, and without a closing edition or volume.
func titleForms(title string) []string {
	plain := withoutBrackets(title)
	raw := []string{title, plain}
	for _, sep := range []string{":", ";", " - ", " – ", " — ", " / ", ", "} {
		if main, _, ok := strings.Cut(plain, sep); ok {
			raw = append(raw, main)
		}
	}
	var out []string
	add := func(t text) {
		if k, ok := t.key(); ok {
			out = append(out, k)
		}
	}
	for _, s := range raw {
		t := fold(s)
		if len(t.at) > 1 && articles[t.word(0)] {
			t = t.from(1, len(t.at))
		}
		add(t)
		n := len(t.at)
		for n > 0 && t.soft(n-1) {
			n--
		}
		add(t.from(0, n))
	}
	return out
}

var creditSplit = strings.NewReplacer(" & ", "\x00", ";", "\x00", " / ", "\x00", ", ", "\x00",
	" and ", "\x00", " And ", "\x00", " feat. ", "\x00", " feat ", "\x00", " ft. ", "\x00",
	" featuring ", "\x00", " with ", "\x00")

// creatorForms returns the whole credit and each person in it, in both orders.
func creatorForms(credit string) []string {
	var out []string
	add := func(t text) {
		if k, ok := t.key(); ok && !anonymous[k] {
			out = append(out, k)
		}
	}
	person := func(s string) {
		t := fold(s)
		add(t)
		if n := len(t.at); n > 1 && n <= 4 {
			out = append(out, t.word(n-1)+t.phrase(0, n-2), t.phrase(1, n-1)+t.word(0))
		}
	}
	person(credit)
	if parts := strings.Split(creditSplit.Replace(credit), "\x00"); len(parts) > 1 {
		for _, p := range parts {
			person(p)
		}
	}
	return out
}

func kindName(kind string) string {
	return lab.IDKind(kind)
}

// code returns the lookup key of a typed identifier, or "" for a value that
// cannot be one. ISBNs and barcodes share one key space, as they do in print.
func code(kind, value string) string {
	kind = kindName(kind)
	value = strings.TrimSpace(value)
	if kind == "" || value == "" {
		return ""
	}
	last := strings.ToLower(value[strings.LastIndexByte(strings.TrimRight(value, "/"), '/')+1:])
	last = strings.TrimRight(last, "/")
	switch kind {
	case "isbn":
		return isbn(compact(value))
	case "barcode":
		return barcode(compact(value))
	case "librivox":
		if n := strings.TrimLeft(value, "0"); n != "" && len(n) <= 18 && digits(n) {
			return "librivox:" + n
		}
		return ""
	case "asin":
		if k := isbn(compact(value)); k != "" {
			return k
		}
		return "asin:" + strings.ToLower(value)
	case "ol_work", "ol_edition", "ol_author":
		if k := openLibrary(last); k != "" {
			return k
		}
	case "mb_release", "mb_release_group", "mb_artist", "mb_recording":
		if u := strings.ReplaceAll(strings.TrimPrefix(last, "urn:uuid:"), "-", ""); uuid(u) {
			return kind + ":" + u
		}
	}
	return kind + ":" + strings.ToLower(value)
}

// broad reports an identifier of a person, which names no single work.
func broad(key string) bool {
	return strings.HasPrefix(key, "mb_artist:") || strings.HasPrefix(key, "ol:") && strings.HasSuffix(key, "a")
}

// codesIn reads identifiers that were written into a name.
func codesIn(phrase string, oneToken bool) []string {
	switch n := len(phrase); {
	case n == 32 && uuid(phrase):
		return []string{"mb_release:" + phrase, "mb_release_group:" + phrase, "mb_recording:" + phrase, "mb_artist:" + phrase}
	case n >= 12 && n <= 14 && digits(phrase):
		return []string{barcode(phrase)}
	case n == 10 && phrase[0] >= '0' && phrase[0] <= '9':
		if k := isbn(phrase); k != "" {
			return []string{k}
		}
	case oneToken && n == 10 && strings.HasPrefix(phrase, "b0"):
		return []string{"asin:" + phrase}
	case n > 13 && strings.HasPrefix(phrase, "isbn"):
		if k := isbn(phrase[4:]); k != "" {
			return []string{k}
		}
	case oneToken && strings.HasPrefix(phrase, "ol"):
		if k := openLibrary(phrase); k != "" {
			return []string{k}
		}
	}
	return nil
}

func compact(s string) string {
	s = strings.TrimPrefix(strings.ToLower(s), "isbn")
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == ':' || unicode.Is(unicode.Pd, r) {
			return -1
		}
		return r
	}, s)
}

func digits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

func uuid(s string) bool {
	return len(s) == 32 && strings.Trim(s, "0123456789abcdef") == ""
}

func openLibrary(s string) string {
	if n := len(s); n > 3 && strings.HasPrefix(s, "ol") && digits(s[2:n-1]) && strings.ContainsRune("wma", rune(s[n-1])) {
		return "ol:" + s
	}
	return ""
}

func barcode(s string) string {
	if n := strings.TrimLeft(s, "0"); len(s) >= 8 && len(s) <= 14 && n != "" && digits(s) {
		return "gtin:" + n
	}
	return ""
}

// isbn accepts a correct ISBN-10 or ISBN-13 and returns the 13-digit key.
func isbn(s string) string {
	check := func(twelve string) byte {
		sum := 0
		for i := range 12 {
			sum += int(twelve[i]-'0') * (1 + 2*(i%2))
		}
		return byte('0' + (10-sum%10)%10)
	}
	switch {
	case len(s) == 13 && digits(s) && (s[:3] == "978" || s[:3] == "979") && check(s) == s[12]:
		return "gtin:" + s
	case len(s) == 10 && digits(s[:9]) && (digits(s[9:]) || s[9] == 'x'):
		sum := 0
		for i := range 9 {
			sum += int(s[i]-'0') * (10 - i)
		}
		if want := (11 - sum%11) % 11; want == 10 && s[9] != 'x' || want < 10 && s[9] != byte('0'+want) {
			return ""
		}
		s = "978" + s[:9]
		return "gtin:" + s + string(check(s))
	}
	return ""
}
