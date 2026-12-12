package classifier

import (
	"sort"
	"strconv"
	"strings"

	"github.com/agnivade/levenshtein"
	"github.com/mozillazg/go-unidecode"
	"github.com/spencernorton/DH-Waypoint/internal/regex"
	"github.com/spencernorton/DH-Waypoint/internal/titlenorm"
)

const levenshteinThreshold = 5

type candidateTieBreak struct {
	PreferLang bool
	Popularity float32
	VoteCount  int64
}

type scoredMatchCandidate struct {
	idx        int
	levDist    int
	tsr        float64
	penalty    int
	preferLang bool
	popularity float32
	voteCount  int64
}

func betterScoredCandidate(a, b scoredMatchCandidate) bool {
	// Distant year mismatches (penalty >= 100) always lose to compatible years,
	// while within compatible years (penalty <= 1) an exact normalized title
	// (levDist == 0) beats a non-exact edit-distance match.
	aCompat := a.penalty <= 1
	bCompat := b.penalty <= 1
	if aCompat != bCompat {
		return aCompat
	}
	if aCompat && bCompat {
		aExact := a.levDist == 0
		bExact := b.levDist == 0
		if aExact != bExact {
			return aExact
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

func rankMatchCandidates[T any](
	target string,
	items []T,
	getCandidates func(T) []string,
	getPenalty func(T) int,
	getTieBreak func(T) candidateTieBreak,
	fuzzyMatchEnabled bool,
) []T {
	ranked, _ := rankMatchCandidatesScored(target, items, getCandidates, getPenalty, getTieBreak, fuzzyMatchEnabled)
	return ranked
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

	var normTarget string
	if fuzzyMatchEnabled {
		normTarget = normalizeTitleForMatch(foldTitlePunct(target))
	} else {
		normTarget = levenshteinNormalizeString(foldTitlePunct(target))
	}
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

		var itemBest *scoredMatchCandidate
		consider := func(c scoredMatchCandidate) {
			if itemBest == nil || betterScoredCandidate(c, *itemBest) {
				copyCand := c
				itemBest = &copyCand
			}
		}

		for _, raw := range candidates {
			if targetNative != "" && nativeMatchKey(raw) == targetNative {
				consider(scoredMatchCandidate{
					idx: i, levDist: 0, tsr: 1.0, penalty: penalty,
					preferLang: tb.PreferLang, popularity: tb.Popularity, voteCount: tb.VoteCount,
				})
				break
			}

			var normCand string
			if fuzzyMatchEnabled {
				normCand = normalizeTitleForMatch(foldTitlePunct(raw))
			} else {
				normCand = levenshteinNormalizeString(foldTitlePunct(raw))
			}
			if normCand == "" {
				continue
			}

			// An exact normalized title is already optimal for this item.
			// Keep scoring other items so aliases and ties still compete.
			if normCand == normTarget {
				consider(scoredMatchCandidate{
					idx: i, levDist: 0, tsr: 1, penalty: penalty,
					preferLang: tb.PreferLang, popularity: tb.Popularity, voteCount: tb.VoteCount,
				})
				break
			}
			if !targetIsJP && firstToken(normCand) != targetFirstTok {
				continue
			}

			levDist := levenshtein.ComputeDistance(normTarget, normCand)
			tsr := tokenSetRatio(normTarget, normCand)
			accepted := levDist <= threshold || (fuzzyMatchEnabled && tsr >= 0.90)
			if !accepted {
				continue
			}
			if fuzzyMatchEnabled && !targetIsJP && levDist > 0 && !isAcceptableFuzzyWordDiff(normTarget, normCand) {
				continue
			}

			consider(scoredMatchCandidate{
				idx: i, levDist: levDist, tsr: tsr, penalty: penalty,
				preferLang: tb.PreferLang, popularity: tb.Popularity, voteCount: tb.VoteCount,
			})
		}

		if itemBest != nil {
			scored = append(scored, *itemBest)
		}
	}

	sort.Slice(scored, func(i, j int) bool {
		return betterScoredCandidate(scored[i], scored[j])
	})

	out := make([]T, len(scored))
	for i, s := range scored {
		out[i] = items[s.idx]
	}
	return out, scored
}

func levenshteinFindBestMatch[T any](target string, items []T, getCandidates func(T) []string) (t T, ok bool) {
	ranked := rankMatchCandidates(target, items, getCandidates, nil, nil, false)
	if len(ranked) == 0 {
		return t, false
	}
	return ranked[0], true
}

func fuzzyFindBestMatch[T any](
	target string,
	items []T,
	getCandidates func(T) []string,
	getYearPenalty func(T) int,
	fuzzyMatchEnabled bool,
) (t T, ok bool) {
	ranked := rankMatchCandidates(target, items, getCandidates, getYearPenalty, nil, fuzzyMatchEnabled)
	if len(ranked) == 0 {
		return t, false
	}
	return ranked[0], true
}

func levenshteinFindMinDistance(target string, candidates []string) int {
	targetIsJP := titlenorm.ContainsJapaneseScript(target)
	targetNative := ""
	if targetIsJP {
		targetNative = nativeMatchKey(target)
	}
	normTarget := levenshteinNormalizeString(foldTitlePunct(target))
	threshold := fuzzyLevThreshold(normTarget)
	targetFirstTok := firstToken(normTarget)
	triedCandidates := make(map[string]struct{}, len(candidates))
	minDistance := -1

	for _, candidate := range candidates {
		if targetNative != "" && nativeMatchKey(candidate) == targetNative {
			return 0
		}
		normCandidate := levenshteinNormalizeString(foldTitlePunct(candidate))
		if normCandidate == "" {
			continue
		}
		if _, ok := triedCandidates[normCandidate]; ok {
			continue
		}
		triedCandidates[normCandidate] = struct{}{}

		if !targetIsJP && firstToken(normCandidate) != targetFirstTok {
			continue
		}

		distance := levenshtein.ComputeDistance(normTarget, normCandidate)
		if distance > threshold {
			continue
		}
		if minDistance == -1 || distance < minDistance {
			minDistance = distance
		}
	}

	return minDistance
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
