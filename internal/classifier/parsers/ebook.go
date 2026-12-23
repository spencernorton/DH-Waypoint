package parsers

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spencernorton/DH-Waypoint/internal/model"
)

// EbookInfo holds deterministically parsed bibliographic metadata extracted from
// an ebook torrent name and primary book file path.
type EbookInfo struct {
	Title        string
	Author       string
	Series       string
	SeriesNumber string
	ISBN13       string
	ISBN10       string
	Year         model.Year
	Format       string // epub, azw3, mobi, pdf
	Language     model.NullLanguage
}

var (
	ebookFormatExtSet = map[string]bool{
		"epub": true,
		"azw3": true,
		"mobi": true,
		"pdf":  true,
	}
	// Exact digit-count ISBN patterns avoid swallowing adjacent publication years
	// (e.g. "9780441172719 1965") and work across underscore-delimited filenames.
	ebookLabeledISBNRe = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])isbn(?:[-:\s]*1[03])?[\s:=#_-]*((?:97[89](?:[-\s]?[0-9]){10})|(?:[0-9](?:[-\s]?[0-9]){8}[-\s]?[0-9xX]))(?:$|[^0-9xX])`)
	ebookBareISBN13Re  = regexp.MustCompile(`(?:^|[^0-9])(97[89](?:[-\s]?[0-9]){10})(?:$|[^0-9])`)
	ebookBracketYearRe = regexp.MustCompile(`[\(\[\{]\s*((?:18|19|20)\d{2})\s*[\)\]\}]`)
	ebookTrailYearRe   = regexp.MustCompile(`[\s._-]+((?:18|19|20)\d{2})\s*$`)
	ebookFormatTagRe   = regexp.MustCompile(`(?i)(?:[\(\[\{]\s*(?:true\s+)?(?:epub|azw3|mobi|pdf|retail|ebook|e-?book|calibre|converted|fixed|ocr|hq|scan|v\d+(?:\.\d+)?)(?:\s*[,/+&\s-]\s*(?:epub|azw3|mobi|pdf|retail|ebook|e-?book|calibre|converted|fixed|ocr|hq|scan|v\d+(?:\.\d+)?))*\s*[\)\]\}]|(?:\b(?:epub|azw3|mobi|pdf|retail|ebook|e-?book)\b)+$)`)
	ebookFormatCueRe   = regexp.MustCompile(`(?i)(?:[\(\[\{][^)\]}]*?\b(epub|azw3|mobi|pdf)\b[^)\]}]*[\)\]\}]|\b(epub|azw3|mobi|pdf)\b(?:\s+(?:retail|e-?book))*\s*$)`)
	ebookEditionTagRe  = regexp.MustCompile(`(?i)[\(\[\{]\s*(?:\d+(?:st|nd|rd|th)\s+ed(?:ition)?|revised(?:\s+edition)?|updated(?:\s+edition)?|unabridged|annotated|illustrated|complete)\s*[\)\]\}]`)
	ebookSeriesTagRe   = regexp.MustCompile(`(?i)^[\[\(]\s*([^\[\]()#]+?)\s*(?:#|book\s*|vol(?:ume)?\.?\s*|part\s*|no\.?\s*)?(\d{1,3}(?:\.\d+)?)\s*[\]\)]$`)
	ebookInlineSeriesRe = regexp.MustCompile(`(?i)[\(\[]\s*([^()\[\]]+?)\s*(?:,?\s*(?:book|vol(?:ume)?\.?|#)\s*|\s+#?)(\d{1,3}(?:\.\d+)?)\s*[\)\]]`)
	ebookBySepRe       = regexp.MustCompile(`(?i)\s+by\s+`)
	ebookEmptyBrackRe  = regexp.MustCompile(`[\(\[\{][\s,;:/._-]*[\)\]\}]`)
	ebookSpaceRe       = regexp.MustCompile(`\s+`)

	ebookGenericVolumeNames = map[string]bool{
		"book": true, "vol": true, "vol.": true, "volume": true,
		"part": true, "pt": true, "pt.": true, "no": true, "no.": true,
		"tome": true, "issue": true, "edition": true, "ed": true, "ed.": true,
	}

	// Foreign explicit tags are always checked before English so mixed-language
	// titles such as "English Grammar (Spanish).epub" or "Dune (French, EPUB) [English]"
	// fail closed to non-English, while space-separated prose parentheticals like
	// "(Make It Stick)" do not trigger 2-letter ISO codes.
	ebookForeignLangRules = []struct {
		code string
		re   *regexp.Regexp
	}{
		{"fr", regexp.MustCompile(`(?i)(?:[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:fr|fre|fra|french|fran[cç]ais)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]|\b(?:french|fran[cç]ais)\s+edition\b)`)},
		{"de", regexp.MustCompile(`(?i)(?:[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:de|ger|deu|german|deutsch)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]|\b(?:german|deutsch)\s+edition\b)`)},
		{"es", regexp.MustCompile(`(?i)(?:[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:es|spa|spanish|espa[nñ]ol|castellano)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]|\b(?:spanish|espa[nñ]ol)\s+edition\b)`)},
		{"it", regexp.MustCompile(`(?i)(?:[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:it|ita|italian|italiano)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]|\b(?:italian|italiano)\s+edition\b)`)},
		{"pt", regexp.MustCompile(`(?i)(?:[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:pt|por|pt-br|portuguese|portugu[eê]s)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]|\b(?:portuguese|portugu[eê]s)\s+edition\b)`)},
		{"ru", regexp.MustCompile(`(?i)[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:ru|rus|russian)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]`)},
		{"pl", regexp.MustCompile(`(?i)[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:pl|pol|polish|polski)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]`)},
		{"nl", regexp.MustCompile(`(?i)[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:nl|dut|nld|dutch|nederlands)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]`)},
		{"ja", regexp.MustCompile(`(?i)[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:ja|jp|jpn|japanese)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]`)},
		{"ko", regexp.MustCompile(`(?i)[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:ko|kor|korean)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]`)},
		{"zh", regexp.MustCompile(`(?i)[\(\[\{](?:[^)\]}]*[,/+|]\s*|\s*)(?:zh|chi|zho|chinese|mandarin)(?:\s*[,/+|][^)\]}]*|\s*)[\)\]\}]`)},
	}
	ebookEnglishLangRule = regexp.MustCompile(`(?i)(?:[\(\[\{]\s*(?:eng(?:lish)?|en-us|en-gb|en)\s*[\)\]\}]|\benglish\s+edition\b)`)
)

// ParseISBN validates a candidate ISBN-10 or ISBN-13 string using its exact
// mathematical check digit. Valid ISBN-10 values are also converted to their
// canonical ISBN-13 equivalent (978 prefix) so lookups unify cleanly.
func ParseISBN(raw string) (isbn13 string, isbn10 string) {
	cleaned := cleanISBNDigits(raw)
	switch len(cleaned) {
	case 13:
		if isValidISBN13(cleaned) {
			return cleaned, isbn13To10(cleaned)
		}
	case 10:
		if isValidISBN10(cleaned) {
			return isbn10To13(cleaned), cleaned
		}
	}
	return "", ""
}

func cleanISBNDigits(raw string) string {
	var sb strings.Builder
	sb.Grow(13)
	for _, r := range raw {
		switch {
		case r >= '0' && r <= '9':
			sb.WriteRune(r)
		case r == 'x' || r == 'X':
			sb.WriteByte('X')
		case r == '-' || r == ' ' || r == '_':
			continue
		default:
			return ""
		}
	}
	return sb.String()
}

func isValidISBN13(s string) bool {
	if len(s) != 13 || (!strings.HasPrefix(s, "978") && !strings.HasPrefix(s, "979")) {
		return false
	}
	sum := 0
	for i := 0; i < 13; i++ {
		ch := s[i]
		if ch < '0' || ch > '9' {
			return false
		}
		d := int(ch - '0')
		if i%2 == 1 {
			sum += d * 3
		} else {
			sum += d
		}
	}
	return sum%10 == 0
}

func isValidISBN10(s string) bool {
	if len(s) != 10 {
		return false
	}
	sum := 0
	for i := 0; i < 10; i++ {
		var d int
		ch := s[i]
		if i == 9 && ch == 'X' {
			d = 10
		} else if ch >= '0' && ch <= '9' {
			d = int(ch - '0')
		} else {
			return false
		}
		sum += d * (10 - i)
	}
	return sum%11 == 0
}

func isbn10To13(isbn10 string) string {
	prefix := "978" + isbn10[:9]
	sum := 0
	for i := 0; i < 12; i++ {
		d := int(prefix[i] - '0')
		if i%2 == 1 {
			sum += d * 3
		} else {
			sum += d
		}
	}
	check := (10 - (sum % 10)) % 10
	return prefix + strconv.Itoa(check)
}

func isbn13To10(isbn13 string) string {
	if !strings.HasPrefix(isbn13, "978") || len(isbn13) != 13 {
		return ""
	}
	core := isbn13[3:12]
	sum := 0
	for i := 0; i < 9; i++ {
		sum += int(core[i]-'0') * (10 - i)
	}
	rem := (11 - (sum % 11)) % 11
	if rem == 10 {
		return core + "X"
	}
	return core + strconv.Itoa(rem)
}

// ExtractISBNs scans text for checksum-verified ISBN-13 / ISBN-10 identifiers.
func ExtractISBNs(text string) (isbn13 string, isbn10 string) {
	if text == "" {
		return "", ""
	}
	for _, m := range ebookLabeledISBNRe.FindAllStringSubmatch(text, 4) {
		if i13, i10 := ParseISBN(m[1]); i13 != "" {
			return i13, i10
		}
	}
	for _, m := range ebookBareISBN13Re.FindAllStringSubmatch(text, 4) {
		if i13, i10 := ParseISBN(m[1]); i13 != "" {
			return i13, i10
		}
	}
	return "", ""
}

// ParseEbook extracts deterministic ebook metadata from a torrent release name
// and file list (supporting EPUB, AZW3, MOBI, and PDF releases).
func ParseEbook(name string, files []model.TorrentFile) EbookInfo {
	var info EbookInfo

	primaryFile := ""
	var primarySize uint
	for _, f := range files {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(f.Path)), ".")
		if !ebookFormatExtSet[ext] {
			continue
		}
		if primaryFile == "" || f.Size > primarySize {
			primaryFile = f.Path
			primarySize = f.Size
			info.Format = ext
		}
	}
	if info.Format == "" {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
		if ebookFormatExtSet[ext] {
			info.Format = ext
		} else if m := ebookFormatCueRe.FindStringSubmatch(name); len(m) == 3 {
			if m[1] != "" {
				info.Format = strings.ToLower(m[1])
			} else if m[2] != "" {
				info.Format = strings.ToLower(m[2])
			}
		}
	}

	// Extract checksum-verified ISBN from name first, then primary book file path.
	info.ISBN13, info.ISBN10 = ExtractISBNs(name)
	if info.ISBN13 == "" && primaryFile != "" {
		info.ISBN13, info.ISBN10 = ExtractISBNs(primaryFile)
	}

	// Honest language detection: explicit tags or non-ASCII script only.
	info.Language = detectEbookLanguage(name, primaryFile)

	// Choose the richest candidate string for bibliographic title/author parsing.
	parseSrc := stripBookExtension(strings.TrimSpace(name))
	if primaryFile != "" {
		base := stripBookExtension(filepath.Base(primaryFile))
		if shouldPreferPrimaryBookFile(parseSrc, base) {
			parseSrc = base
		}
	}

	// Remove only checksum-validated ISBN spans before parsing title & author.
	cleaned := stripValidISBNSpans(parseSrc)
	cleaned = ebookEmptyBrackRe.ReplaceAllString(cleaned, " ")
	cleaned = strings.ReplaceAll(cleaned, "_", " ")
	cleaned = replaceDotsIfFilenameStyle(cleaned)

	// Extract publication year from bracketed tags first (avoids eating title "1984").
	if m := ebookBracketYearRe.FindStringSubmatch(cleaned); len(m) == 2 {
		if y, err := strconv.Atoi(m[1]); err == nil && y >= 1800 && y <= 2100 {
			info.Year = model.Year(y)
			cleaned = strings.Replace(cleaned, m[0], " ", 1)
		}
	}

	// Strip format, edition, and explicit language bracket tags.
	for range 4 {
		prev := cleaned
		cleaned = strings.TrimSpace(ebookFormatTagRe.ReplaceAllString(cleaned, " "))
		cleaned = strings.TrimSpace(ebookEditionTagRe.ReplaceAllString(cleaned, " "))
		for _, rule := range ebookForeignLangRules {
			cleaned = strings.TrimSpace(rule.re.ReplaceAllString(cleaned, " "))
		}
		cleaned = strings.TrimSpace(ebookEnglishLangRule.ReplaceAllString(cleaned, " "))
		cleaned = strings.TrimSpace(ebookEmptyBrackRe.ReplaceAllString(cleaned, " "))
		if cleaned == prev {
			break
		}
	}
	cleaned = strings.TrimSpace(ebookSpaceRe.ReplaceAllString(cleaned, " "))
	cleaned = strings.Trim(cleaned, " -|•:")

	// Check trailing year only if substantial text precedes it AND it is not a
	// dash-delimited title itself (e.g. "George Orwell - 1984").
	if info.Year.IsNil() {
		if loc := ebookTrailYearRe.FindStringSubmatchIndex(cleaned); len(loc) == 4 {
			sepAndYear := cleaned[loc[0]:loc[1]]
			prefix := strings.TrimSpace(cleaned[:loc[0]])
			isDashTitle := strings.HasPrefix(sepAndYear, " - ") || strings.HasSuffix(prefix, "-")
			if !isDashTitle && len(prefix) >= 4 {
				if y, err := strconv.Atoi(cleaned[loc[2]:loc[3]]); err == nil && y >= 1800 && y <= 2100 {
					info.Year = model.Year(y)
					cleaned = prefix
				}
			}
		}
	}

	// Parse Author / Series / Title structure.
	author, series, seriesNum, title := splitEbookStructure(cleaned)
	info.Author = normalizeAuthorName(author)
	info.Series = cleanBookSegment(series)
	info.SeriesNumber = strings.TrimSpace(seriesNum)
	info.Title = cleanBookSegment(title)

	// Extract inline trailing series tag like "Dune (Dune Chronicles #1)".
	// Refuse generic volume designators ("Book 2", "Volume 4", "Part 2") and
	// self-named sequels ("Dune (Dune #2)") so sequel numbers remain in Title.
	if info.Series == "" && info.Title != "" {
		if m := ebookInlineSeriesRe.FindStringSubmatch(info.Title); len(m) == 3 {
			seriesCand := cleanBookSegment(m[1])
			seriesNumCand := strings.TrimSpace(m[2])
			candTitle := cleanBookSegment(strings.Replace(info.Title, m[0], " ", 1))
			lowerSeries := strings.ToLower(seriesCand)
			isGenericVol := ebookGenericVolumeNames[lowerSeries]
			isSelfNamedSequel := strings.EqualFold(seriesCand, candTitle) && seriesNumCand != "1" && seriesNumCand != "01"
			if candTitle != "" && seriesCand != "" && !isGenericVol && !isSelfNamedSequel {
				info.Series = seriesCand
				info.SeriesNumber = seriesNumCand
				info.Title = candTitle
			}
		}
	}

	return info
}

func stripValidISBNSpans(s string) string {
	stripWith := func(in string, re *regexp.Regexp) string {
		matches := re.FindAllStringSubmatchIndex(in, 8)
		if len(matches) == 0 {
			return in
		}
		var sb strings.Builder
		last := 0
		for _, loc := range matches {
			if len(loc) < 4 {
				continue
			}
			cand := in[loc[2]:loc[3]]
			if i13, _ := ParseISBN(cand); i13 != "" {
				// Keep any non-ISBN leading/trailing delimiter character outside group 1
				// except for the labeled "ISBN ..." prefix.
				start := loc[0]
				end := loc[3]
				if start < last {
					continue
				}
				if start < loc[2] && !strings.Contains(strings.ToLower(in[start:loc[2]]), "isbn") {
					// Bare regex captured a leading delimiter character; preserve it.
					start = loc[2]
				} else if start < loc[2] {
					// Labeled regex may have captured one non-alnum UTF-8 rune before "isbn";
					// advance by full rune width so multi-byte delimiters (em-dash, NBSP, etc.)
					// never produce truncated invalid UTF-8.
					if r, size := utf8.DecodeRuneInString(in[start:]); r != 'i' && r != 'I' && size > 0 {
						start += size
					}
				}
				sb.WriteString(in[last:start])
				sb.WriteByte(' ')
				last = end
			}
		}
		sb.WriteString(in[last:])
		return sb.String()
	}
	out := stripWith(s, ebookLabeledISBNRe)
	out = stripWith(out, ebookBareISBN13Re)
	return out
}

func splitEbookStructure(cleaned string) (author, series, seriesNum, title string) {
	if cleaned == "" {
		return "", "", "", ""
	}
	// Pattern 1: Dash-delimited segments ("Author - [Series 03] - Title" or "Author - Title")
	// Evaluated before " by " when the leading dash segment looks like an author so
	// titles containing " by " ("Stephen King - Stand by Me") parse accurately.
	parts := splitDashSegments(cleaned)
	if len(parts) >= 3 {
		if m := ebookSeriesTagRe.FindStringSubmatch(parts[1]); len(m) == 3 {
			return parts[0], m[1], m[2], strings.Join(parts[2:], " - ")
		}
		// Sometimes "Author - Series 03 - Title" without brackets.
		if sName, sNum, ok := splitUnbracketedSeries(parts[1]); ok {
			return parts[0], sName, sNum, strings.Join(parts[2:], " - ")
		}
		return parts[0], "", "", strings.Join(parts[1:], " - ")
	}
	if len(parts) == 2 {
		left, right := parts[0], parts[1]
		if looksLikeInvertedAuthor(right) && !looksLikeInvertedAuthor(left) {
			return right, "", "", left
		}
		if looksLikeAuthorCandidate(left) {
			return left, "", "", right
		}
		if looksLikeAuthorCandidate(right) {
			return right, "", "", left
		}
		return left, "", "", right
	}

	// Pattern 2: "Title by Author" (when no dash-delimited author structure exists)
	if loc := ebookBySepRe.FindStringIndex(cleaned); loc != nil {
		left := cleanBookSegment(cleaned[:loc[0]])
		right := cleanBookSegment(cleaned[loc[1]:])
		if left != "" && right != "" && len(strings.Fields(right)) <= 6 {
			return right, "", "", left
		}
	}

	return "", "", "", cleaned
}

func splitDashSegments(s string) []string {
	raw := strings.Split(s, " - ")
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

var unbracketedSeriesRe = regexp.MustCompile(`(?i)^([A-Za-z][A-Za-z0-9'\s:&-]+?)\s+(?:book\s+|vol(?:ume)?\.?\s+|#)?(\d{1,3}(?:\.\d+)?)$`)

func splitUnbracketedSeries(seg string) (string, string, bool) {
	m := unbracketedSeriesRe.FindStringSubmatch(strings.TrimSpace(seg))
	if len(m) != 3 {
		return "", "", false
	}
	name := strings.TrimSpace(m[1])
	if len(name) < 2 || len(strings.Fields(name)) > 6 {
		return "", "", false
	}
	return name, m[2], true
}

func looksLikeInvertedAuthor(seg string) bool {
	parts := strings.Split(seg, ",")
	if len(parts) != 2 {
		return false
	}
	last := strings.Fields(strings.TrimSpace(parts[0]))
	first := strings.Fields(strings.TrimSpace(parts[1]))
	return len(last) >= 1 && len(last) <= 2 && len(first) >= 1 && len(first) <= 3
}

func looksLikeAuthorCandidate(seg string) bool {
	fields := strings.Fields(seg)
	if len(fields) == 0 || len(fields) > 5 {
		return false
	}
	if strings.ContainsAny(seg, ":?!") {
		return false
	}
	// Reject obvious title-starting articles when no comma is present.
	firstLower := strings.ToLower(fields[0])
	if !strings.Contains(seg, ",") && (firstLower == "the" || firstLower == "a" || firstLower == "an") {
		return false
	}
	for _, r := range seg {
		if unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func normalizeAuthorName(raw string) string {
	s := cleanBookSegment(raw)
	if s == "" {
		return ""
	}
	if looksLikeInvertedAuthor(s) {
		parts := strings.SplitN(s, ",", 2)
		s = strings.TrimSpace(parts[1]) + " " + strings.TrimSpace(parts[0])
	}
	return strings.TrimSpace(ebookSpaceRe.ReplaceAllString(s, " "))
}

func stripBookExtension(s string) string {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(s)), ".")
	if ebookFormatExtSet[ext] {
		return strings.TrimSuffix(s, filepath.Ext(s))
	}
	return s
}

func shouldPreferPrimaryBookFile(nameStem, fileStem string) bool {
	if fileStem == "" {
		return false
	}
	if nameStem == "" {
		return true
	}
	// Prefer primary file stem if the root torrent folder name is generic.
	lower := strings.ToLower(nameStem)
	for _, generic := range []string{"ebook", "ebooks", "book", "books", "epub", "pdf", "new folder"} {
		if lower == generic {
			return true
		}
	}
	return false
}

func replaceDotsIfFilenameStyle(s string) string {
	if strings.Contains(s, " ") || strings.Count(s, ".") < 2 {
		return s
	}
	// Avoid clobbering author initials like "J.R.R.Tolkien" only when spaces exist;
	// for pure dot-separated scene/release names ("Frank.Herbert.-.Dune.1965"),
	// expand dots to spaces cleanly.
	return strings.ReplaceAll(s, ".", " ")
}

func cleanBookSegment(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, " -–—|•:")
	for len(s) >= 2 {
		if (s[0] == '(' && s[len(s)-1] == ')') ||
			(s[0] == '[' && s[len(s)-1] == ']') ||
			(s[0] == '{' && s[len(s)-1] == '}') {
			s = strings.TrimSpace(s[1 : len(s)-1])
			s = strings.Trim(s, " -–—|•:")
			continue
		}
		break
	}
	return strings.TrimSpace(ebookSpaceRe.ReplaceAllString(s, " "))
}

func detectEbookLanguage(name, primaryFile string) model.NullLanguage {
	combined := name + " " + primaryFile
	// 1. Non-ASCII non-Latin script hints (strictly non-English; unmarked Latin stays unknown!).
	// Scan language-specific scripts (Cyrillic, Kana, Hangul, Arabic) before Han
	// so Japanese titles mixing Kanji + Hiragana/Katakana map to "ja", not "zh".
	hasHan := false
	for _, r := range combined {
		switch {
		case r >= 0x0400 && r <= 0x04FF:
			return model.ParseLanguage("ru")
		case r >= 0x3040 && r <= 0x30FF:
			return model.ParseLanguage("ja")
		case r >= 0xAC00 && r <= 0xD7AF:
			return model.ParseLanguage("ko")
		case r >= 0x0600 && r <= 0x06FF:
			return model.ParseLanguage("ar")
		case r >= 0x4E00 && r <= 0x9FFF:
			hasHan = true
		}
	}
	if hasHan {
		return model.ParseLanguage("zh")
	}
	// 2. Explicit foreign bracketed tags / "<lang> edition" take precedence over English.
	for _, rule := range ebookForeignLangRules {
		if rule.re.MatchString(combined) {
			return model.ParseLanguage(rule.code)
		}
	}
	// 3. Explicit English bracketed tags / "English edition".
	if ebookEnglishLangRule.MatchString(combined) {
		return model.ParseLanguage("en")
	}
	return model.NullLanguage{}
}
