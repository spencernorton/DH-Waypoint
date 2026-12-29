package classifier

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	"github.com/stretchr/testify/require"
)

type admissionCatalog struct {
	tmdb.Client
	seasons []int
	calls   []int64
	fail    error
}

func (c *admissionCatalog) SearchTv(context.Context, tmdb.SearchTvRequest) (r tmdb.SearchTvResponse, err error) {
	for i := range c.seasons {
		r.Results = append(r.Results, tmdb.SearchTvResult{ID: int64(i + 1), Name: "Synthetic Orbit", Popularity: float32(100 - i), VoteCount: 30})
	}
	return
}
func (c *admissionCatalog) TvDetails(_ context.Context, req tmdb.TvDetailsRequest) (tmdb.TvDetailsResponse, error) {
	c.calls = append(c.calls, req.SeriesID)
	if req.SeriesID == 1 && c.fail != nil {
		return tmdb.TvDetailsResponse{}, c.fail
	}
	d := tvDetailsFixture(req.SeriesID, "Synthetic Orbit", "2020-01-01", c.seasons[req.SeriesID-1], nil, 100, 30)
	d.ExternalIDs.IMDbID = "tt0000702"
	d.ExternalIDs.TVDBID = 887766
	return d, nil
}
func TestAdmissionTVRequiresFeasibleUnambiguousSeries(t *testing.T) {
	unavailable := errors.New("provider busy")
	for _, tc := range []struct {
		name    string
		seasons []int
		fail    error
		wantErr error
		wantID  string
		calls   []int64
	}{
		{"unique title outweighs a season it lacks", []int{1}, nil, nil, "1", []int64{1}},
		{"empty entry loses to a show with the season", []int{0, 6}, nil, nil, "2", []int64{1, 2}},
		{"no namesake has the season", []int{1, 2, 1, 3}, nil, classification.ErrUnmatched, "", []int64{1, 2, 3, 4}},
		{"too many namesakes to check", []int{1, 1, 1, 1, 1, 1, 1, 1, 9}, nil, classification.ErrUnmatched, "", []int64{1, 2, 3, 4, 5, 6, 7, 8}},
		{"next season of a namesake", []int{5, 9}, nil, nil, "2", []int64{1, 2}},
		{"popular namesake also feasible", []int{8, 6}, nil, classification.ErrUnmatched, "", []int64{1, 2}},
		{"episode resolves tie", []int{1, 9}, nil, nil, "2", []int64{1, 2}},
		{"details unavailable", []int{8, 9}, unavailable, unavailable, "", []int64{1}},
		{"removed candidate", []int{8, 9}, tmdb.ErrNotFound, nil, "2", []int64{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &admissionCatalog{seasons: tc.seasons, fail: tc.fail}
			got, err := LookupTMDBBySearch(t.Context(), client, model.ContentTypeTvShow, "Synthetic Orbit", 0, model.Episodes{}.AddEpisode(6, 1), false, true, nil)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.calls, client.calls)
			require.Equal(t, tc.wantID, got.ID)
			if err == nil {
				for src, want := range map[string]string{"tmdb": tc.wantID, "imdb": "tt0000702", "tvdb": "887766"} {
					id, ok := got.Identifier(src)
					require.True(t, ok)
					require.Equal(t, want, id)
				}
			}
		})
	}
}

func BenchmarkRankAdmissionAliases(b *testing.B) {
	titles := []string{"Synthetic Orbit"}
	for range 64 {
		titles = append(titles, "Synthetic Orbit Alternative Designation")
	}
	candidates := [][]string{titles}
	b.ReportAllocs()
	for b.Loop() {
		ranked, _ := rankMatchCandidatesScored("Synthetic Orbit", 0, candidates, func(t []string) []string { return t }, nil, nil, true)
		if len(ranked) != 1 {
			b.Fatal("missing title")
		}
	}
}

type admissionMovieCatalog struct {
	tmdb.Client
	details    int
	detailDate string
	gone       int64
}

func (m *admissionMovieCatalog) SearchMovie(context.Context, tmdb.SearchMovieRequest) (tmdb.SearchMovieResponse, error) {
	return tmdb.SearchMovieResponse{Results: []tmdb.SearchMovieResult{{ID: 77, Title: "Synthetic Orbit", ReleaseDate: "2002-01-01"}}}, nil
}
func (m *admissionMovieCatalog) MovieDetails(_ context.Context, req tmdb.MovieDetailsRequest) (tmdb.MovieDetailsResponse, error) {
	m.details++
	if req.ID == m.gone {
		return tmdb.MovieDetailsResponse{}, tmdb.ErrNotFound
	}
	return tmdb.MovieDetailsResponse{ID: req.ID, Title: "Synthetic Orbit", ReleaseDate: m.detailDate}, nil
}
func TestAdmissionMovieRejectsDistantYearBeforeFetchingDetails(t *testing.T) {
	m := &admissionMovieCatalog{detailDate: "2002-01-01"}
	_, err := LookupTMDBBySearch(t.Context(), m, model.ContentTypeMovie, "Synthetic Orbit", 2023, nil, false, true, nil)
	require.ErrorIs(t, err, classification.ErrUnmatched)
	require.Zero(t, m.details)
	c, err := LookupTMDBBySearch(t.Context(), m, model.ContentTypeMovie, "Synthetic Orbit", 2003, nil, false, true, nil)
	require.NoError(t, err)
	require.Equal(t, "77", c.ID)
	require.Equal(t, 1, m.details)
	// Details can disagree with a stale summary of a namesake.
	m.detailDate = "2025-07-12"
	_, err = LookupTMDBBySearch(t.Context(), m, model.ContentTypeMovie, "Synthetic Orbit", 2002, nil, false, true, nil)
	require.ErrorIs(t, err, classification.ErrUnmatched)
}

func TestAdmissionWeighsLocalTieWithLiveHits(t *testing.T) {
	m := &admissionMovieCatalog{detailDate: "2002-01-01"}
	// TMDB's search does not know that a better-known film shares the title.
	tie := func(votes int64) *AmbiguousTitleError {
		return &AmbiguousTitleError{candidates: []tmdbCandidate{{
			id: 9, titles: []string{"The Lamplighter", "Synthetic Orbit"},
			tie: candidateTieBreak{VoteCount: votes, OwnTitles: 1},
		}}}
	}
	require.ErrorIs(t, tie(1), classification.ErrUnmatched)
	for _, tc := range []struct {
		local *AmbiguousTitleError
		want  string
	}{{nil, "77"}, {tie(70), ""}, {tie(2900), "9"}} {
		c, err := LookupTMDBBySearch(t.Context(), m, model.ContentTypeMovie, "Synthetic Orbit", 2002, nil, false, true, tc.local)
		require.Equal(t, tc.want, c.ID)
		require.Equal(t, tc.want == "", errors.Is(err, classification.ErrUnmatched))
	}
}

func TestAmbiguousTopConfidenceDisambiguation(t *testing.T) {
	dominant := []scoredMatchCandidate{
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 2400, popularity: 80},
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 2, popularity: 0.6},
	}
	require.False(t, ambiguousTop(model.ContentTypeMovie, dominant, false), "dominant established title must beat obscure 2-vote namesake")

	genuineTie := []scoredMatchCandidate{
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 450, popularity: 40},
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 180, popularity: 25},
	}
	require.True(t, ambiguousTop(model.ContentTypeMovie, genuineTie, false), "two established namesakes must still abstain without year")

	maskedThirdRival := []scoredMatchCandidate{
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 2400, popularity: 80},
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 2, popularity: 50},
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 450, popularity: 20},
	}
	require.True(t, ambiguousTop(model.ContentTypeMovie, maskedThirdRival, false), "an established 3rd rival masked by a high-popularity low-vote 2nd candidate must still abstain")

	// A year that fits only one of two established namesakes settles it.
	remake := []scoredMatchCandidate{
		{penalty: 0, voteCount: 180},
		{penalty: distantYearPenalty, voteCount: 450},
	}
	require.False(t, ambiguousTop(model.ContentTypeMovie, remake, true))
	twins := []scoredMatchCandidate{{voteCount: 20}, {voteCount: 15}}
	require.True(t, ambiguousTop(model.ContentTypeMovie, twins, true), "same title, same year, similar votes")
}

func TestExactTitleEvidence(t *testing.T) {
	type work struct {
		titles []string
		own    int
		year   int
		votes  int64
	}
	for _, tc := range []struct {
		name  string
		year  int
		works []work
		want  int
	}{
		{"known film sold under another title beats an obscure namesake", 2013, []work{
			{[]string{"Paper Lantern"}, 1, 2013, 3},
			{[]string{"The Lamplighter", "Paper Lantern"}, 1, 2013, 2900},
		}, 1},
		{"own title a year off beats an obscure film once retitled", 1984, []work{
			{[]string{"The Lamplighter", "Paper Lantern"}, 1, 1984, 4},
			{[]string{"Paper Lantern"}, 1, 1985, 300},
		}, 1},
		{"literal wording beats a dropped article", 0, []work{
			{[]string{"The Paper Lantern"}, 1, 1991, 5},
			{[]string{"Paper Lantern"}, 1, 2024, 5},
		}, 1},
		{"impossible year loses whatever its votes", 1984, []work{
			{[]string{"Paper Lantern"}, 1, 2019, 90000},
			{[]string{"The Lamplighter", "Paper Lantern"}, 1, 1984, 0},
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, scored := rankMatchCandidatesScored("Paper Lantern", 0, tc.works,
				func(w work) []string { return w.titles },
				func(w work) int { return yearProximityPenalty(tc.year, w.year) },
				func(w work) candidateTieBreak { return candidateTieBreak{VoteCount: w.votes, OwnTitles: w.own} }, true)
			require.Len(t, scored, 2)
			require.Equal(t, tc.want, scored[0].idx)
		})
	}
}

type aliasCatalog struct {
	admissionCatalog
	aliases map[int64]string
}

func (c *aliasCatalog) TvDetails(ctx context.Context, req tmdb.TvDetailsRequest) (tmdb.TvDetailsResponse, error) {
	d, err := c.admissionCatalog.TvDetails(ctx, req)
	d.AlternativeTitles.Results = []tmdb.AlternativeTitle{{Iso3166_1: "xx", Title: c.aliases[req.SeriesID]}}
	return d, err
}

// TMDB finds shows by alternate titles that its search results do not carry.
func TestAdmissionConfirmsAlternateTitles(t *testing.T) {
	client := &aliasCatalog{admissionCatalog{seasons: []int{3, 3}}, map[int64]string{2: "Orbita Sintetica"}}
	lookup := func(ctx context.Context, title string, season int) (string, error) {
		client.calls = nil
		c, err := LookupTMDBBySearch(ctx, client, model.ContentTypeTvShow, title, 0, model.Episodes{}.AddSeason(season), false, true, nil)
		return c.ID, err
	}
	id, err := lookup(t.Context(), "Orbita Sintetica", 2)
	require.NoError(t, err)
	require.Equal(t, "2", id)
	_, err = lookup(t.Context(), "Orbita Sintetico", 2)
	require.ErrorIs(t, err, classification.ErrUnmatched, "a near miss of an alternate title is no match")
	_, err = lookup(t.Context(), "Orbita Sintetica", 6)
	require.ErrorIs(t, err, classification.ErrUnmatched, "an alternate title does not outweigh a season the show lacks")

	// A guessed title must be exact and fit the season, even the show's own.
	client.seasons = []int{3}
	guess := WithSearchExactTitle(t.Context())
	for _, tc := range []struct {
		title  string
		season int
		want   string
		guess  string
	}{{"Synthetic Orbit", 2, "1", "1"}, {"Synthetic Orbits", 2, "1", ""}, {"Synthetic Orbit", 6, "1", ""}} {
		id, err = lookup(t.Context(), tc.title, tc.season)
		require.NoError(t, err)
		require.Equal(t, tc.want, id)
		id, _ = lookup(guess, tc.title, tc.season)
		require.Equal(t, tc.guess, id, "%s S%02d as a guess", tc.title, tc.season)
	}
}

type namesake struct {
	title, alias, country string
	first, last           string
	running               bool
	seasons               int
	votes                 int64
	unlisted, deleted     bool
}

type namesakeCatalog struct {
	tmdb.Client
	shows []namesake
}

func (c namesakeCatalog) SearchTv(context.Context, tmdb.SearchTvRequest) (r tmdb.SearchTvResponse, _ error) {
	for i, s := range c.shows {
		r.Results = append(r.Results, tmdb.SearchTvResult{
			ID: int64(i + 1), Name: s.title, FirstAirDate: s.first, OriginCountry: []string{s.country}, VoteCount: s.votes,
		})
	}
	return
}

func (c namesakeCatalog) TvDetails(_ context.Context, req tmdb.TvDetailsRequest) (tmdb.TvDetailsResponse, error) {
	s := c.shows[req.SeriesID-1]
	if s.deleted {
		return tmdb.TvDetailsResponse{}, tmdb.ErrNotFound
	}
	d := tvDetailsFixture(req.SeriesID, s.title, s.first, s.seasons, nil, 1, s.votes)
	d.LastAirDate, d.InProduction = s.last, s.running
	d.AlternativeTitles.Results = []tmdb.AlternativeTitle{{Title: s.alias}}
	if !s.unlisted {
		d.ExternalIDs.TVDBID = 880000 + req.SeriesID
	}
	return d, nil
}

func TestAdmissionTellsNamesakesApart(t *testing.T) {
	const orbit = "Synthetic Orbit"
	aired := func(s namesake, first, last string) namesake {
		s.first, s.last = first, last
		return s
	}
	show := namesake{title: orbit, first: "2001-01-01", last: "2024-01-01", country: "US", seasons: 9, votes: 30}
	twin, unlisted, british := show, show, show
	twin.votes = 40
	unlisted.votes, unlisted.unlisted = 20, true
	british.country = "GB"
	famous, obscure := show, show
	famous.votes, famous.seasons = 400, 2
	obscure.votes = 3
	eighties := aired(twin, "1981-01-01", "1989-01-01")
	short := show
	short.seasons = 2
	renamed := show
	renamed.title, renamed.alias = "The Lamplighter", orbit
	renamed.seasons = 2
	australian := show
	australian.title = orbit + " AU"
	article, plural := show, show
	article.title, plural.title = "The "+orbit, orbit+"s"

	season := func(n int) model.Episodes { return model.Episodes{}.AddSeason(n) }
	dated := WithSearchAirDated(t.Context(), true)
	guess := WithSearchExactTitle(t.Context())
	for name, tc := range map[string]struct {
		ctx      context.Context
		title    string
		year     model.Year
		episodes model.Episodes
		shows    []namesake
		want     string
	}{
		"equally known":                          {nil, orbit, 0, season(2), []namesake{show, twin}, ""},
		"famous one lacks the season":            {nil, orbit, 0, season(7), []namesake{famous, obscure}, "2"},
		"only one is on TVDB":                    {nil, orbit, 0, season(2), []namesake{unlisted, show}, "2"},
		"only one was on air that day":           {dated, orbit, 2016, nil, []namesake{eighties, show}, "2"},
		"no namesake, off air according to TMDB": {dated, orbit, 2016, nil, []namesake{eighties}, "1"},
		"only one was on air that season":        {nil, orbit, 0, season(2016), []namesake{eighties, show}, "2"},
		"only one was on air that year":          {nil, orbit, 2016, nil, []namesake{eighties, show}, "2"},
		"only planned, never on air":             {nil, orbit, 2026, nil, []namesake{aired(show, "", "")}, ""},
		"first air date missing":                 {nil, orbit, 2023, nil, []namesake{aired(show, "", "2024-01-01")}, "1"},
		"other name, one season ahead of TMDB":   {nil, orbit, 0, season(3), []namesake{renamed}, "1"},
		"other name, two seasons ahead":          {nil, orbit, 0, season(4), []namesake{renamed}, ""},
		"season of another year, own title":      {nil, orbit, 2016, season(2), []namesake{show}, "1"},
		"the same but for the article":           {nil, orbit, 2016, season(2), []namesake{article}, "1"},
		"the same, title a near miss":            {nil, orbit, 2016, season(2), []namesake{plural}, ""},
		"near miss from another country":         {nil, orbit + " US", 0, season(2), []namesake{australian}, ""},
		"guess with its country":                 {WithSearchCountry(guess, "GB"), orbit, 0, season(2), []namesake{twin, british}, "2"},
		"guess with its country, season ahead":   {WithSearchCountry(guess, "US"), orbit, 0, season(3), []namesake{short}, "1"},
		"guess without a country, season ahead":  {guess, orbit, 0, season(3), []namesake{short}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.ctx == nil {
				tc.ctx = t.Context()
			}
			got, err := LookupTMDBBySearch(tc.ctx, namesakeCatalog{shows: tc.shows}, model.ContentTypeTvShow, tc.title, tc.year, tc.episodes, false, true, nil)
			require.Equal(t, tc.want, got.ID)
			require.Equal(t, tc.want == "", errors.Is(err, classification.ErrUnmatched))
		})
	}
}

// TMDB renames shows. Releases and the local catalogue keep the former title.
func TestAdmissionKeepsFormerTitle(t *testing.T) {
	client := namesakeCatalog{shows: []namesake{{title: "The Lamplighter", first: "2001-01-01", seasons: 3, votes: 30}}}
	local := &AmbiguousTitleError{candidates: []tmdbCandidate{{id: 1, titles: []string{"Synthetic Orbit"}}}}
	got, err := LookupTMDBBySearch(t.Context(), client, model.ContentTypeTvShow, "Synthetic Orbit", 0, model.Episodes{}.AddSeason(2), false, true, local)
	require.NoError(t, err)
	require.Equal(t, "1", got.ID)
}

// TMDB deletes entries, sports events for example. The stored show stays usable
// unless a live entry fits, or a second deleted one that fits as well and is not
// the same show. A live entry that is only planned, or was not on air at the time,
// does not count.
func TestAdmissionKeepsDeletedShow(t *testing.T) {
	const orbit = "Synthetic Orbit"
	gone := namesake{title: orbit, deleted: true}
	stored := func(id int64) tmdbCandidate {
		c := model.Content{Type: model.ContentTypeTvShow, Source: model.SourceTmdb, ID: strconv.FormatInt(id, 10), Title: orbit, Attributes: []model.ContentAttribute{
			{Source: model.SourceTmdb, Key: tmdb.AttrKeyNumberOfSeasons, Value: "3"},
		}}
		return tmdbCandidate{id: id, titles: []string{orbit}, stored: &c}
	}
	uncounted := func(id int64) tmdbCandidate { // saved before the season count was kept
		c := stored(id)
		c.stored.Attributes = nil
		return c
	}
	twin := func(id int64) tmdbCandidate { // added again after it was deleted
		c := stored(id)
		c.stored.Attributes = append(c.stored.Attributes, model.ContentAttribute{Source: model.SourceImdb, Key: "id", Value: "tt0000001"})
		return c
	}
	planned := namesake{title: orbit, seasons: 1}
	later := namesake{title: orbit, first: "2027-01-01", running: true, seasons: 1}
	for name, tc := range map[string]struct {
		shows  []namesake
		local  []tmdbCandidate
		season int
		want   string
	}{
		"nothing else fits":       {[]namesake{gone}, []tmdbCandidate{stored(1)}, 2, "1"},
		"one season short":        {[]namesake{gone}, []tmdbCandidate{stored(1)}, 4, "1"},
		"a live entry fits":       {[]namesake{gone, {title: orbit, first: "2001-01-01", seasons: 3, votes: 30}}, []tmdbCandidate{stored(1)}, 2, "2"},
		"two were deleted":        {[]namesake{gone, gone}, []tmdbCandidate{stored(1), stored(2)}, 2, ""},
		"it never had the season": {[]namesake{gone}, []tmdbCandidate{stored(1)}, 9, ""},
		"it is not stored":        {[]namesake{gone}, nil, 2, ""},
		"another is planned":      {[]namesake{gone, planned}, []tmdbCandidate{stored(1)}, 2, "1"},
		"the planned one first":   {[]namesake{planned, gone}, []tmdbCandidate{stored(2)}, 2, "2"},
		"season named by a year":  {[]namesake{gone, planned}, []tmdbCandidate{uncounted(1)}, 2026, "1"},
		"another came later":      {[]namesake{gone, later}, []tmdbCandidate{uncounted(1)}, 2026, "1"},
		"two gone, one planned":   {[]namesake{gone, gone, planned}, []tmdbCandidate{stored(1), stored(2)}, 2, ""},
		"only a planned one":      {[]namesake{planned}, nil, 1, "1"},
		"one title fits better":   {[]namesake{{title: "SyntheticOrbit", deleted: true}, gone, planned}, []tmdbCandidate{stored(1), uncounted(2)}, 2026, "2"},
		"one is a season short":   {[]namesake{gone, gone}, []tmdbCandidate{stored(1), uncounted(2)}, 4, "2"},
		"one show, added twice":   {[]namesake{gone, gone, planned}, []tmdbCandidate{twin(1), twin(2)}, 2, "1"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := LookupTMDBBySearch(t.Context(), namesakeCatalog{shows: tc.shows}, model.ContentTypeTvShow, orbit, 0,
				model.Episodes{}.AddSeason(tc.season), false, true, &AmbiguousTitleError{candidates: tc.local})
			require.Equal(t, tc.want, got.ID)
			require.Equal(t, tc.want == "", errors.Is(err, classification.ErrUnmatched))
		})
	}
	// A guess needs the season, and a year that fits.
	for _, tc := range []struct {
		season int
		year   model.Year
		want   string
	}{{2, 0, "1"}, {4, 0, ""}, {2, 2016, ""}} {
		got, _ := LookupTMDBBySearch(WithSearchExactTitle(t.Context()), namesakeCatalog{shows: []namesake{gone}}, model.ContentTypeTvShow, orbit, tc.year,
			model.Episodes{}.AddSeason(tc.season), false, true, &AmbiguousTitleError{candidates: []tmdbCandidate{stored(1)}})
		require.Equal(t, tc.want, got.ID, "%+v", tc)
	}
}

// So does a stored film, unless a live one fits better.
func TestAdmissionKeepsDeletedFilm(t *testing.T) {
	m := &admissionMovieCatalog{detailDate: "2002-01-01", gone: 9}
	for _, tc := range []struct {
		stored, title string
		year          model.Year
		yearOff       int
		want          string
	}{
		{"Synthetic Lanterns", "Synthetic Lanterns", 2002, 1, "9"},
		{"Synthetic Lanterns", "Synthetic Lanterns", 0, 0, "9"},
		{"Synthetic Lanterns", "Synthetic Lantern", 2002, 0, "9"},
		{"Synthetic Lanterns", "Synthetic Lantern", 2002, 1, ""},
		{"Synthetic Lanterns", "Synthetic Lantern", 0, 0, ""},
		{"Synthetic Orbits", "Synthetic Orbit", 2002, 0, "77"},
	} {
		stored := model.Content{Type: model.ContentTypeMovie, Source: model.SourceTmdb, ID: "9", Title: tc.stored}
		local := &AmbiguousTitleError{candidates: []tmdbCandidate{{id: 9, titles: []string{stored.Title}, penalty: tc.yearOff, stored: &stored}}}
		got, err := LookupTMDBBySearch(t.Context(), m, model.ContentTypeMovie, tc.title, tc.year, nil, false, true, local)
		require.Equal(t, tc.want == "", errors.Is(err, classification.ErrUnmatched), "%+v: %v", tc, err)
		require.Equal(t, tc.want, got.ID, "%+v", tc)
	}
}

func TestGuessedFilmYear(t *testing.T) {
	nextYear := scoredMatchCandidate{penalty: 1}
	require.True(t, nextYear.stands(model.ContentTypeMovie, "Orbit", false))
	require.True(t, nextYear.stands(model.ContentTypeMovie, "Synthetic Orbit", true))
	require.False(t, nextYear.stands(model.ContentTypeMovie, "Orbit", true), "one guessed word needs the exact year")
}
