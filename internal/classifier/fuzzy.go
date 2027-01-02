package classifier

import (
	"math"
	"strings"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/titlenorm"
)

// The canonical title normalizer lives in internal/titlenorm (extracted from
// this file so non-classifier packages — the family registry builder first —
// key titles identically without importing the classifier). These delegating
// wrappers keep the classifier's internal call sites and tests unchanged.

func normalizeTitleForMatch(s string) string { return titlenorm.NormalizeTitleForMatch(s) }

func kanaToRomaji(s string) string { return titlenorm.KanaToRomaji(s) }

func nativeMatchKey(s string) string { return titlenorm.NativeMatchKey(s) }

// tokenSetRatio returns the Jaccard similarity (intersection/union) of the
// word-token sets of normalised strings a and b, in [0, 1]. This is equivalent
// to a Jaccard over type sets (duplicate tokens are deduplicated).
// foldTitlePunct makes the fuzzy scorer punctuation-insensitive — which
// titlenorm.FamilyKey's comment has long assumed it was. NormalizeTitleForMatch
// keeps mid-title punctuation, but fuzzyFindBestMatch compares tokens by exact
// equality in its first-token precision gate and in tokenSetRatio, and it runs
// the gate BEFORE the Levenshtein distance that would have absorbed a comma.
// So a title like "Planes, Trains and Automobiles" normalised to first token
// "planes," and was discarded against a release's "planes"; the 2026-09-22
// benchmark measured 322 of 3,344 gold rows lost this way
// (docs/project/benchmarks.md).
//
// Apostrophes are deleted ("Grey's" -> "Greys", "'97" -> "97"); every other
// punctuation or symbol rune becomes a word break ("Drive-Ins" -> "Drive Ins",
// "Dexter:" -> "Dexter"). '&' is left for NormalizeTitleForMatch to expand to
// "and". Folding runs on the raw string BEFORE normalisation, so both sides of
// a comparison get identical article and roman-numeral handling: "X-Men" and
// "X Men" now normalise alike instead of to "x-men" and "10 men".
func foldTitlePunct(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\'' || r == '\u2019' || r == '\u2018' || r == '`':
			// dropped: an apostrophe joins, it does not separate
		case r == '&':
			b.WriteRune(r)
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func tokenSetRatio(a, b string) float64 {
	aToks := tokenSet(a)
	bToks := tokenSet(b)

	if len(aToks) == 0 && len(bToks) == 0 {
		return 1.0
	}
	if len(aToks) == 0 || len(bToks) == 0 {
		return 0.0
	}

	intersect := 0
	for tok := range aToks {
		if bToks[tok] {
			intersect++
		}
	}

	union := len(aToks) + len(bToks) - intersect
	return float64(intersect) / float64(union)
}

// tokenSet splits a normalised string into its word tokens and returns them
// as a set (map[string]bool).
func tokenSet(s string) map[string]bool {
	fields := strings.Fields(s)
	set := make(map[string]bool, len(fields))
	for _, f := range fields {
		set[f] = true
	}
	return set
}

// fuzzyLevThreshold returns the length-scaled Levenshtein acceptance threshold:
//
//	min(levenshteinThreshold, ceil(0.15 * len(normalisedQuery)))
//
// This matches the existing constant for short titles and scales up for longer
// ones, improving recall on verbose titles without loosening precision on short ones.
func fuzzyLevThreshold(normQuery string) int {
	scaled := int(math.Ceil(0.15 * float64(len(normQuery))))
	if scaled < levenshteinThreshold {
		return scaled
	}
	return levenshteinThreshold
}

// firstToken returns the first whitespace-separated token of s, or "" if s is
// empty. Used in the precision gate.
func firstToken(s string) string {
	if s == "" {
		return ""
	}
	idx := strings.IndexByte(s, ' ')
	if idx == -1 {
		return s
	}
	return s[:idx]
}

// Year penalties. A film is refused above 1. A show only loses to a namesake
// whose year fits, because the year in its name may be any air date.
const (
	unknownYearPenalty      = 2
	distantYearPenalty      = 3
	incompatibleYearPenalty = 100
)

// yearProximityPenalty returns a score penalty for a candidate whose release
// year differs from the query year. Exact match = 0, +-1 year = 1, anything
// else = incompatibleYearPenalty, so compatible years win. A zero queryYear
// means no penalty.
func yearProximityPenalty(queryYear, candidateYear int) int {
	if queryYear == 0 {
		return 0
	}
	if candidateYear == 0 {
		return unknownYearPenalty
	}
	if diff := absInt(queryYear - candidateYear); diff <= 1 {
		return diff
	}
	return incompatibleYearPenalty
}

// seriesYearPenalty scores a show against the year in a release name. That is
// nearly always the premiere year, sometimes the year the named season aired,
// about one season a year after it. A show cannot have aired before it
// premiered. In a dated episode ("Show 2026.03.02") the year says nothing else.
// Without a year, a season numbered by year ("Show S2016E05") is an air year.
func seriesYearPenalty(queryYear, premiereYear, season int, dated bool) int {
	switch {
	case queryYear == 0 && season >= 1900 && premiereYear > season+1:
		return incompatibleYearPenalty
	case queryYear == 0 && season >= 1900 && premiereYear > season:
		return 1 // a winter season can be numbered by the year before
	case queryYear == 0:
		return 0
	case premiereYear > queryYear+1 || dated && premiereYear > queryYear:
		return incompatibleYearPenalty
	case premiereYear == 0:
		return distantYearPenalty
	case dated || premiereYear == queryYear:
		return 0
	case absInt(queryYear-premiereYear) <= 1 || absInt(queryYear-(premiereYear+max(season, 1)-1)) <= 1:
		return 1
	}
	return distantYearPenalty
}

func latestSeason(episodes model.Episodes) int {
	latest := 0
	for season := range episodes {
		latest = max(latest, season)
	}
	return latest
}
