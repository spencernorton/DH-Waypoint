package classifier

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/agnivade/levenshtein"
	"github.com/mozillazg/go-unidecode"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/regex"
	"github.com/spencernorton/DH-Waypoint/internal/titlenorm"
)

const levenshteinThreshold = 5

type candidateTieBreak struct {
	PreferLang bool
	Popularity float32
	VoteCount  int64
	// OwnTitles counts the leading titles that are the work's own. The rest
	// are aliases. Zero means every title is its own.
	OwnTitles int
	// Unlisted marks a show known to have no TVDB id.
	Unlisted bool
}

type scoredMatchCandidate struct {
	idx        int
	levDist    int
	alias      bool
	literal    bool
	sameWords  bool // literal, or but for a leading "The"
	tsr        float64
	penalty    int
	preferLang bool
	popularity float32
	voteCount  int64
	unlisted   bool
}

// score weighs an exact title match. A point is a factor of ten in votes: the
// better known of two namesakes is the likelier release, unless its title is
// only an alias or its year is off. "Redemption (2013)" is the well-known film
// sold under that name, but "Trancers (1984)" is not an obscure one retitled.
// Release names follow TVDB: 98% of the shows they mean are listed there, but
// only 69% of the namesakes.
func (c scoredMatchCandidate) score() float64 {
	s := math.Log10(float64(c.voteCount)+1) - 2*float64(c.penalty)
	if !c.alias {
		s += 2
	}
	if c.literal {
		s++
	}
	if c.preferLang {
		s++
	}
	if c.unlisted {
		s--
	}
	return s
}

func betterScoredCandidate(a, b scoredMatchCandidate) bool {
	// An impossible year always loses, then a near miss to an exact title.
	aCompat := a.penalty < incompatibleYearPenalty
	bCompat := b.penalty < incompatibleYearPenalty
	if aCompat != bCompat {
		return aCompat
	}
	if (a.levDist == 0) != (b.levDist == 0) {
		return a.levDist == 0
	}
	if a.levDist == 0 {
		if as, bs := a.score(), b.score(); as != bs {
			return as > bs
		}
	}
	if a.penalty != b.penalty {
		return a.penalty < b.penalty
	}
	if a.levDist != b.levDist {
		return a.levDist < b.levDist
	}
	if a.tsr != b.tsr {
		return a.tsr > b.tsr
	}
	if a.preferLang != b.preferLang {
		return a.preferLang
	}
	if a.popularity != b.popularity {
		return a.popularity > b.popularity
	}
	if a.voteCount != b.voteCount {
		return a.voteCount > b.voteCount
	}
	return a.idx < b.idx
}

func rankMatchCandidatesScored[T any](
	target string,
	items []T,
	getCandidates func(T) []string,
	getPenalty func(T) int,
	getTieBreak func(T) candidateTieBreak,
	fuzzyMatchEnabled bool,
) ([]T, []scoredMatchCandidate) {
	if len(items) == 0 {
		return nil, nil
	}

	targetIsJP := titlenorm.ContainsJapaneseScript(target)
	targetNative := ""
	if targetIsJP {
		targetNative = nativeMatchKey(target)
	}

	normalize := levenshteinNormalizeString
	if fuzzyMatchEnabled {
		normalize = normalizeTitleForMatch
	}
	normTarget := normalize(foldTitlePunct(target))
	literalTarget := levenshteinNormalizeString(foldTitlePunct(target))
	threshold := fuzzyLevThreshold(normTarget)
	targetFirstTok := firstToken(normTarget)

	var scored []scoredMatchCandidate
	for i, item := range items {
		candidates := getCandidates(item)
		penalty := 0
		if getPenalty != nil {
			penalty = getPenalty(item)
		}
		var tb candidateTieBreak
		if getTieBreak != nil {
			tb = getTieBreak(item)
		}

		// All aliases of a title have the same penalty and tie breakers.
		best := scoredMatchCandidate{idx: i, penalty: penalty, preferLang: tb.PreferLang, popularity: tb.Popularity, voteCount: tb.VoteCount, unlisted: tb.Unlisted, levDist: -1}
		for n, raw := range candidates {
			alias := tb.OwnTitles > 0 && n >= tb.OwnTitles
			normCand := normalize(foldTitlePunct(raw))
			native := (raw == target && normTarget != "") || (targetNative != "" && nativeMatchKey(raw) == targetNative)
			if native || normCand != "" && (normCand == normTarget || fuzzyMatchEnabled && sameLetters(normCand, normTarget)) {
				// The first exact title is the strongest: own titles come first.
				best.levDist, best.tsr, best.alias = 0, 1, alias
				wording := levenshteinNormalizeString(foldTitlePunct(raw))
				best.literal = native || wording == literalTarget
				best.sameWords = native || strings.TrimPrefix(wording, "the ") == strings.TrimPrefix(literalTarget, "the ")
				break
			}
			if normCand == "" || (!targetIsJP && firstToken(normCand) != targetFirstTok) || !sameCountryTail(normTarget, normCand) {
				continue
			}
			dist := levenshtein.ComputeDistance(normTarget, normCand)
			if best.levDist >= 0 && dist > best.levDist {
				continue
			}
			ratio := tokenSetRatio(normTarget, normCand)
			if dist > threshold && (!fuzzyMatchEnabled || ratio < 0.90) {
				continue
			}
			if fuzzyMatchEnabled && !targetIsJP && !isAcceptableFuzzyWordDiff(normTarget, normCand) {
				continue
			}
			if dist != best.levDist || ratio > best.tsr {
				best.levDist, best.tsr, best.alias = dist, ratio, alias
			}
		}
		if best.levDist >= 0 {
			scored = append(scored, best)
		}
	}

	if len(scored) > 1 {
		sort.Slice(scored, func(i, j int) bool { return betterScoredCandidate(scored[i], scored[j]) })
	}

	out := make([]T, len(scored))
	for i, s := range scored {
		out[i] = items[s.idx]
	}
	return out, scored
}

// withoutYear takes the release year off titles that end in it. A release of the
// yearly event "Lantern Night 2018" names the year once, and the parser reads it
// as the year alone.
func withoutYear(titles []string, wanted string, year model.Year) []string {
	suffix := " " + strconv.Itoa(int(year))
	if year.IsNil() || strings.HasSuffix(wanted, suffix) {
		return titles
	}
	out := make([]string, len(titles))
	for i, t := range titles {
		out[i] = strings.TrimSuffix(t, suffix)
	}
	return out
}

// sameLetters reports whether two normalized titles differ only in where their
// words break ("it s the easter beagle", "blackadder"). Short titles are left
// out: "us 2" is not "us2".
func sameLetters(a, b string) bool {
	a, b = strings.ReplaceAll(a, " ", ""), strings.ReplaceAll(b, " ", "")
	return len(a) >= 8 && a == b
}

// sameCountryTail reports whether a near miss keeps the country the wanted title
// ends with. "Big Brother UK" is one letter away from "Big Brother US".
func sameCountryTail(target, candidate string) bool {
	last := func(s string) string { return s[strings.LastIndexByte(s, ' ')+1:] }
	switch country := last(target); country {
	case "us", "usa", "uk", "au", "nz", "ca":
		return last(candidate) == country
	}
	return true
}

func fuzzyFindBestMatch[T any](
	target string,
	items []T,
	getCandidates func(T) []string,
	getYearPenalty func(T) int,
	fuzzyMatchEnabled bool,
) (t T, ok bool) {
	ranked, _ := rankMatchCandidatesScored(target, items, getCandidates, getYearPenalty, nil, fuzzyMatchEnabled)
	if len(ranked) == 0 {
		return t, false
	}
	return ranked[0], true
}

func levenshteinNormalizeString(str string) string {
	return regex.NormalizeString(unidecode.Unidecode(str))
}

var fuzzyStopWords = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "in": true, "on": true,
	"to": true, "and": true, "or": true, "for": true, "at": true, "by": true,
	"from": true, "with": true, "as": true, "is": true, "it": true, "its": true,
}

// isAcceptableFuzzyWordDiff prevents edit-distance collisions between distinct
// works that share a template (e.g., "12 dates of christmas" vs
// "12 toys of christmas", or "oceans 11" vs "oceans 12") while preserving
// genuine typos, punctuation folds, plurals, and minor subtitle omissions.
func isAcceptableFuzzyWordDiff(normTarget, normCand string) bool {
	tToks := strings.Fields(normTarget)
	cToks := strings.Fields(normCand)
	if len(tToks) == 0 || len(cToks) == 0 {
		return false
	}

	// 1. Non-year integer tokens (sequels, counts, event numbers) must match.
	tNums := nonYearNumericSet(tToks)
	cNums := nonYearNumericSet(cToks)
	if len(tNums) != len(cNums) {
		return false
	}
	for n := range tNums {
		if !cNums[n] {
			return false
		}
	}

	// 2. When both sides contain differing content words (a substitution rather
	// than pure insertion/omission), require every substituted word to pair with
	// a close typo or plural inflection rather than an unrelated noun.
	tSet := make(map[string]bool, len(tToks))
	for _, w := range tToks {
		tSet[w] = true
	}
	cSet := make(map[string]bool, len(cToks))
	for _, w := range cToks {
		cSet[w] = true
	}
	var onlyT, onlyC []string
	for w := range tSet {
		if !cSet[w] && !fuzzyStopWords[w] {
			onlyT = append(onlyT, w)
		}
	}
	for w := range cSet {
		if !tSet[w] && !fuzzyStopWords[w] {
			onlyC = append(onlyC, w)
		}
	}
	if len(onlyT) == 0 || len(onlyC) == 0 {
		return true
	}
	for _, a := range onlyT {
		matched := false
		for _, b := range onlyC {
			if isPlausibleWordTypoOrInflection(a, b) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func nonYearNumericSet(toks []string) map[string]bool {
	out := make(map[string]bool)
	for _, tok := range toks {
		v, err := strconv.Atoi(tok)
		if err != nil || v < 0 {
			continue
		}
		if v >= 1900 && v <= 2099 && len(tok) == 4 {
			continue
		}
		out[strconv.Itoa(v)] = true
	}
	return out
}

func isPlausibleWordTypoOrInflection(a, b string) bool {
	if a == b {
		return true
	}
	if a+"s" == b || b+"s" == a || a+"es" == b || b+"es" == a {
		return true
	}
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	d := levenshtein.ComputeDistance(a, b)
	if d == 1 && minLen >= 4 {
		return true
	}
	if d == 2 && minLen >= 7 {
		return true
	}
	// Compound-word split/join already covered when onlyT or onlyC is empty;
	// allow 2-char edit when both words share a strong 4-rune prefix (e.g.
	// colour/color or British/US spelling).
	if d <= 2 && minLen >= 5 && a[:3] == b[:3] {
		return true
	}
	return false
}
