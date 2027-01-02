//go:build cataloglab

package parsers

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// EbookLabText is one release name or path component read for offline
// catalogue evaluation. Unlike ParseEbook it keeps every identifier and tag, so
// a caller can see evidence that disagrees.
type EbookLabText struct {
	Info        EbookInfo // ParseEbook applied to the identifier-free text
	ISBNs       []string  // distinct checksum-valid identifiers as ISBN-13, sorted
	InvalidISBN bool      // a labelled or 978/979 identifier failed validation
	Languages   []string  // explicit bracketed language tags, two-letter codes
	Formats     []string  // explicit bracketed file formats
	Years       []int     // explicit bracketed years
	Text        string    // input without identifiers and pure tag groups
}

var (
	ebookLabGroupRe   = regexp.MustCompile(`[\(\[\{]([^()\[\]{}]*)[\)\]\}]`)
	ebookLabTagCutRe  = regexp.MustCompile(`[\s,;/+|&_-]+`)
	ebookLabDashes    = strings.NewReplacer("‐", "-", "‑", "-", "‒", "-", "–", "-", "—", "-")
	ebookLabHyphenRe  = regexp.MustCompile(`(?i)\be[-_\s]books?\b`)
	ebookLabSceneRe   = regexp.MustCompile(`(?i)([._](?:epub|azw3|mobi|pdf|ebook|retail))-[a-z0-9]{2,12}$`)
	ebookLabNoiseTags = map[string]bool{
		"retail": true, "ebook": true, "true": true, "calibre": true, "converted": true,
		"fixed": true, "ocr": true, "hq": true, "scan": true, "kindle": true, "edition": true,
	}
	ebookLabLanguageNames = map[string]string{
		"english": "en", "german": "de", "deutsch": "de", "french": "fr", "francais": "fr", "français": "fr",
		"spanish": "es", "espanol": "es", "español": "es", "castellano": "es", "italian": "it", "italiano": "it",
		"portuguese": "pt", "portugues": "pt", "português": "pt", "russian": "ru", "polish": "pl", "polski": "pl",
		"dutch": "nl", "nederlands": "nl", "japanese": "ja", "korean": "ko", "chinese": "zh", "mandarin": "zh",
		"swedish": "sv", "svenska": "sv", "danish": "da", "dansk": "da", "norwegian": "no", "norsk": "no",
		"finnish": "fi", "suomi": "fi", "czech": "cs", "hungarian": "hu", "magyar": "hu", "turkish": "tr",
		"greek": "el", "arabic": "ar", "hebrew": "he", "ukrainian": "uk", "romanian": "ro",
	}
	ebookLabLanguageCodes = map[string]string{
		"en": "en", "eng": "en", "de": "de", "ger": "de", "deu": "de", "fr": "fr", "fre": "fr", "fra": "fr",
		"es": "es", "spa": "es", "it": "it", "ita": "it", "pt": "pt", "por": "pt", "ru": "ru", "rus": "ru",
		"pl": "pl", "pol": "pl", "nl": "nl", "dut": "nl", "nld": "nl", "ja": "ja", "jp": "ja", "jpn": "ja",
		"ko": "ko", "kor": "ko", "zh": "zh", "chi": "zh", "zho": "zh", "sv": "sv", "swe": "sv", "da": "da",
		"dan": "da", "no": "no", "nor": "no", "nb": "no", "fi": "fi", "fin": "fi", "cs": "cs", "cze": "cs",
		"ces": "cs", "hu": "hu", "hun": "hu", "tr": "tr", "tur": "tr", "el": "el", "gre": "el", "ell": "el",
		"ar": "ar", "ara": "ar", "he": "he", "heb": "he", "uk": "uk", "ukr": "uk", "ro": "ro", "rum": "ro", "ron": "ro",
	}
)

// EbookLabLanguage returns a two-letter code for a language name or, when
// codes is set, an ISO 639 code or locale. Codes are unsafe in running text,
// where "it" and "de" are ordinary words.
func EbookLabLanguage(word string, codes bool) string {
	w := strings.ToLower(strings.TrimSpace(word))
	if c := ebookLabLanguageNames[w]; c != "" || !codes {
		return c
	}
	if i := strings.IndexAny(w, "-_"); i > 0 {
		w = w[:i]
	}
	return ebookLabLanguageCodes[w]
}

// ParseEbookLabText reads one name without choosing between identifiers.
func ParseEbookLabText(raw string) EbookLabText {
	var out EbookLabText
	text := stripBookExtension(strings.TrimSpace(raw))
	if !strings.ContainsRune(text, ' ') {
		text = ebookLabSceneRe.ReplaceAllString(text, "$1")
	}
	out.ISBNs, text, out.InvalidISBN = ExtractAllISBNsLab(text)
	text = ebookLabHyphenRe.ReplaceAllString(text, "ebook")
	out.Info = ParseEbook(text, nil)
	out.Text = ebookLabGroupRe.ReplaceAllStringFunc(text, func(group string) string {
		var langs, formats []string
		var years []int
		known := 0
		for _, tag := range ebookLabTagCutRe.Split(group[1:len(group)-1], -1) {
			tag = strings.ToLower(strings.TrimSpace(tag))
			if tag == "" {
				continue
			}
			known++
			switch {
			case ebookFormatExtSet[tag]:
				formats = append(formats, tag)
			case ebookLabNoiseTags[tag]:
			case EbookLabLanguage(tag, true) != "":
				langs = append(langs, EbookLabLanguage(tag, true))
			default:
				y, err := strconv.Atoi(tag)
				if err != nil || len(tag) != 4 || y < 1800 || y > 2030 {
					return group
				}
				years = append(years, y)
			}
		}
		if known == 0 {
			return " "
		}
		out.Languages = append(out.Languages, langs...)
		out.Formats = append(out.Formats, formats...)
		out.Years = append(out.Years, years...)
		return " "
	})
	return out
}

// ExtractAllISBNsLab returns every checksum-valid identifier as ISBN-13, so the
// ISBN-10 and ISBN-13 of one edition compare equal. rest omits identifier
// spans. invalid reports a labelled or 978/979 number that failed validation.
func ExtractAllISBNsLab(text string) (isbns []string, rest string, invalid bool) {
	s := ebookLabDashes.Replace(text)
	var out strings.Builder
	prev := ' '
	add := func(isbn string) {
		if !slices.Contains(isbns, isbn) {
			isbns = append(isbns, isbn)
		}
	}
	for i := 0; i < len(s); {
		r, width := utf8.DecodeRuneInString(s[i:])
		inWord := unicode.IsLetter(prev) || unicode.IsDigit(prev)
		if !inWord && len(s) >= i+4 && strings.EqualFold(s[i:i+4], "isbn") {
			isbn, end := readLabelledISBN(s, i+4)
			if isbn != "" {
				add(isbn)
			} else {
				invalid = true
			}
			out.WriteByte(' ')
			prev, i = ' ', end
			continue
		}
		if !inWord && r >= '0' && r <= '9' {
			isbn, end, bad := readBareISBN(s, i, false)
			if end > i {
				if bad {
					invalid = true
				} else {
					add(isbn)
				}
				out.WriteByte(' ')
				prev, i = ' ', end
				continue
			}
		}
		out.WriteString(s[i : i+width])
		prev, i = r, i+width
	}
	slices.Sort(isbns)
	return isbns, out.String(), invalid
}

func isISBNSeparator(c byte) bool { return c == '-' || c == ' ' || c == '_' }

// readLabelledISBN reads the number after an "ISBN" label. Without a valid
// number it still returns the end of the damaged digits so they never leak
// into a title.
func readLabelledISBN(s string, at int) (string, int) {
	skip := func(i int) int {
		for i < len(s) && (isISBNSeparator(s[i]) || strings.IndexByte(":=#.", s[i]) >= 0) {
			i++
		}
		return i
	}
	start := skip(at)
	starts := []int{start}
	if start+2 < len(s) && (s[start:start+2] == "10" || s[start:start+2] == "13") && (s[start+2] < '0' || s[start+2] > '9') {
		starts = []int{skip(start + 2), start}
	}
	for _, from := range starts {
		if isbn, end, bad := readBareISBN(s, from, true); end > from && !bad {
			return isbn, end
		}
	}
	end := starts[0]
	for end < len(s) && (s[end] >= '0' && s[end] <= '9' || s[end] == 'x' || s[end] == 'X' || s[end] == '-') {
		end++
	}
	return "", end
}

// readBareISBN returns end == at when the text there is not an identifier.
func readBareISBN(s string, at int, labelled bool) (isbn string, end int, bad bool) {
	if raw, e := readISBNDigits(s, at, 13, true); e > 0 && (strings.HasPrefix(raw, "978") || strings.HasPrefix(raw, "979")) {
		i13, _ := ParseISBN(raw)
		return i13, e, i13 == ""
	}
	if raw, e := readISBNDigits(s, at, 10, labelled); e > 0 {
		if i13, _ := ParseISBN(raw); i13 != "" {
			return i13, e, false
		}
	}
	return "", at, false
}

func readISBNDigits(s string, at, n int, spaces bool) (string, int) {
	digits := make([]byte, 0, n)
	i := at
	for ; i < len(s) && len(digits) < n; i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', n == 10 && len(digits) == 9 && (c == 'x' || c == 'X'):
			digits = append(digits, c)
		case len(digits) > 0 && !isISBNSeparator(s[i-1]) && (c == '-' || spaces && isISBNSeparator(c)):
		default:
			return "", 0
		}
	}
	if len(digits) != n {
		return "", 0
	}
	if next, _ := utf8.DecodeRuneInString(s[i:]); i < len(s) && (unicode.IsLetter(next) || unicode.IsDigit(next)) {
		return "", 0
	}
	// A hyphen followed by more digits means a longer, unrelated number.
	if i+1 < len(s) && s[i] == '-' && s[i+1] >= '0' && s[i+1] <= '9' {
		return "", 0
	}
	return string(digits), i
}
