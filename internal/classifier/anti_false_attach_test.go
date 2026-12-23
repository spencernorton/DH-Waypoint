package classifier

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAntiFalseAttachBlocksCoreNounAndSequelSwaps(t *testing.T) {
	type item struct {
		title string
		year  int
		lang  string
		pop   float32
	}
	getTitles := func(i item) []string { return []string{i.title} }
	getYear := func(q int) func(item) int {
		return func(i item) int { return yearProximityPenalty(q, i.year) }
	}

	// Regression: "The 12 Dates of Christmas" (2026) must NEVER false-attach to "12 Toys of Christmas" (2025).
	_, ok := fuzzyFindBestMatch(
		"The 12 Dates of Christmas",
		[]item{{title: "12 Toys of Christmas", year: 2025}},
		getTitles,
		getYear(2026),
		true,
	)
	require.False(t, ok, "distinct core noun swap (dates -> toys) must be rejected")

	// Regression: sequel/event number swaps must be rejected even with lev <= 1.
	_, ok = fuzzyFindBestMatch(
		"Ocean's 11",
		[]item{{title: "Ocean's 12", year: 2004}},
		getTitles,
		getYear(2004),
		true,
	)
	require.False(t, ok, "sequel number swap (11 -> 12) must be rejected")

	// Legitimate minor typos and spelling differences must still match.
	got, ok := fuzzyFindBestMatch(
		"Schindlers List",
		[]item{{title: "Schindler's List", year: 1993}},
		getTitles,
		getYear(1993),
		true,
	)
	require.True(t, ok)
	require.Equal(t, "Schindler's List", got.title)

	got2, ok2 := fuzzyFindBestMatch(
		"Good Neighbours",
		[]item{{title: "Good Neighbors", year: 2010}},
		getTitles,
		getYear(2010),
		true,
	)
	require.True(t, ok2)
	require.Equal(t, "Good Neighbors", got2.title)

	// English-original disambiguation: Big Mouth (2017, en) beats Big Mouth (2022, ko)
	// even if the Korean series has higher popularity when PreferLang is active.
	ranked, scored := rankMatchCandidatesScored(
		"Big Mouth",
		0,
		[]item{
			{title: "Big Mouth", year: 2022, lang: "ko", pop: 95.0},
			{title: "Big Mouth", year: 2017, lang: "en", pop: 40.0},
		},
		getTitles,
		nil,
		func(i item) candidateTieBreak {
			return candidateTieBreak{PreferLang: i.lang == "en", Popularity: i.pop}
		},
		true,
	)
	require.Len(t, ranked, 2)
	require.Equal(t, 2017, ranked[0].year)
	require.True(t, scored[0].preferLang)
	require.False(t, scored[1].preferLang)
}
