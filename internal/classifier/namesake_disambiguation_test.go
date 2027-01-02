package classifier

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	"github.com/stretchr/testify/require"
)

// namesakeFilm is an invented film. Its search result can have another date
// than its details.
type namesakeFilm struct {
	id              int64
	title, searched string
	released        string
	country         string
	votes           int64
}

type namesakeClient struct {
	tmdb.Client
	films    []namesakeFilm
	shows    []tmdb.TvDetailsResponse
	episodes map[int64]string // the title of S01E13
}

func (c namesakeClient) SearchMovie(context.Context, tmdb.SearchMovieRequest) (r tmdb.SearchMovieResponse, _ error) {
	for _, f := range c.films {
		r.Results = append(r.Results, tmdb.SearchMovieResult{ID: f.id, Title: f.title, OriginalTitle: f.title, ReleaseDate: f.searched, VoteCount: f.votes})
	}
	return r, nil
}

func (c namesakeClient) MovieDetails(_ context.Context, req tmdb.MovieDetailsRequest) (d tmdb.MovieDetailsResponse, _ error) {
	for _, f := range c.films {
		if f.id == req.ID {
			d.ID, d.Title, d.OriginalTitle, d.ReleaseDate, d.VoteCount = f.id, f.title, f.title, f.released, f.votes
			if f.country != "" {
				d.ProductionCountries = append(d.ProductionCountries, struct {
					Iso3166_1 string `json:"iso_3166_1"`
					Name      string `json:"name"`
				}{Iso3166_1: f.country})
			}
			return d, nil
		}
	}
	return d, tmdb.ErrNotFound
}

func (c namesakeClient) SearchTv(context.Context, tmdb.SearchTvRequest) (r tmdb.SearchTvResponse, _ error) {
	for _, d := range c.shows {
		r.Results = append(r.Results, tmdb.SearchTvResult{ID: d.ID, Name: d.Name, OriginalName: d.Name, VoteCount: d.VoteCount})
	}
	return r, nil
}

func (c namesakeClient) TvDetails(_ context.Context, req tmdb.TvDetailsRequest) (tmdb.TvDetailsResponse, error) {
	for _, d := range c.shows {
		if d.ID == req.SeriesID {
			return d, nil
		}
	}
	return tmdb.TvDetailsResponse{}, tmdb.ErrNotFound
}

func (c namesakeClient) TvSeason(_ context.Context, req tmdb.TvSeasonRequest) (r tmdb.TvSeasonResponse, _ error) {
	r.Episodes = append(r.Episodes, struct {
		EpisodeNumber int    `json:"episode_number"`
		Name          string `json:"name"`
	}{EpisodeNumber: 13, Name: c.episodes[req.SeriesID]})
	return r, nil
}

func namesakeSeries(id int64, first, last string, votes int64, seasonDates ...string) tmdb.TvDetailsResponse {
	d := tmdb.TvDetailsResponse{ID: id, Name: "Slate Harbour", OriginalName: "Slate Harbour", FirstAirDate: first, LastAirDate: last, NumberOfSeasons: len(seasonDates), VoteCount: votes}
	d.ExternalIDs.TVDBID = 500 + id
	for i, date := range seasonDates {
		d.Seasons = append(d.Seasons, struct {
			AirDate      string `json:"air_date"`
			EpisodeCount int    `json:"episode_count"`
			ID           int64  `json:"id"`
			Name         string `json:"name"`
			Overview     string `json:"overview"`
			PosterPath   string `json:"poster_path"`
			SeasonNumber int    `json:"season_number"`
		}{SeasonNumber: i + 1, EpisodeCount: 20, AirDate: date})
	}
	return d
}

func TestNamesakeFilms(t *testing.T) {
	t.Parallel()
	const title = "Amber Quarry"
	for name, tt := range map[string]struct {
		films   []namesakeFilm
		year    model.Year
		country string
		want    string
	}{
		"details contradict the better known film": {year: 2015, want: "2", films: []namesakeFilm{
			{id: 1, title: title, searched: "2015-01-01", released: "1985-01-01", votes: 5000},
			{id: 2, title: title, searched: "2015-06-01", released: "2015-06-01", votes: 20},
		}},
		"no other film of that title": {year: 2015, films: []namesakeFilm{
			{id: 1, title: title, searched: "2015-01-01", released: "1985-01-01", votes: 5000},
			{id: 2, title: "Amber Quarries", searched: "2015-06-01", released: "2015-06-01", votes: 20},
		}},
		"the other film is off as well": {year: 2015, films: []namesakeFilm{
			{id: 1, title: title, searched: "2015-01-01", released: "1985-01-01", votes: 5000},
			{id: 2, title: title, searched: "2015-06-01", released: "1999-06-01", votes: 20},
		}},
		"country, without a year": {country: "GB", want: "2", films: []namesakeFilm{
			{id: 1, title: title, searched: "2015-01-01", released: "2015-01-01", votes: 5000, country: "US"},
			{id: 2, title: title, searched: "1991-06-01", released: "1991-06-01", votes: 20, country: "GB"},
		}},
		"two films of the country": {country: "GB", films: []namesakeFilm{
			{id: 1, title: title, searched: "2015-01-01", released: "2015-01-01", votes: 60, country: "GB"},
			{id: 2, title: title, searched: "1991-06-01", released: "1991-06-01", votes: 50, country: "GB"},
		}},
		"country of another title": {country: "GB", year: 2015, films: []namesakeFilm{
			{id: 1, title: "Amber Quarries", searched: "2015-01-01", released: "2015-01-01", votes: 60, country: "GB"},
		}},
		"country not listed": {country: "GB", year: 2015, films: []namesakeFilm{
			{id: 1, title: title, searched: "2015-01-01", released: "2015-01-01", votes: 60},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			if tt.country != "" {
				ctx = WithSearchCountryOnly(WithSearchExactTitle(ctx), tt.country)
			}
			got, err := LookupTMDBBySearch(ctx, namesakeClient{films: tt.films}, model.ContentTypeMovie, title, tt.year, nil, false, true, nil)
			if tt.want == "" {
				require.ErrorIs(t, err, classification.ErrUnmatched)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got.ID)
		})
	}
}

// Search results without dates leave the premiere to the details.
func TestNamesakeSeriesDetails(t *testing.T) {
	t.Parallel()
	season := func(n int) model.Episodes { return model.Episodes{}.AddEpisode(n, 3) }
	first := namesakeSeries(1, "1990-01-01", "1995-01-01", 400, "1990-01-01", "1991-01-01", "1994-01-01")
	second := namesakeSeries(2, "2012-01-01", "2021-05-01", 300, "2012-01-01", "2014-01-01", "2021-01-01")
	for name, tt := range map[string]struct {
		year     model.Year
		episodes model.Episodes
		aired    model.Date
		want     string
	}{
		"premiere year":                 {year: 2012, episodes: season(1), want: "2"},
		"premiere year of the older":    {year: 1990, episodes: season(1), want: "1"},
		"season that aired after a gap": {year: 2021, episodes: season(3), want: "2"},
		"before either":                 {year: 1980, episodes: season(1)},
		"day in the run of one":         {year: 1993, aired: parseDate("1993-04-05"), want: "1"},
		"day after the only candidate":  {year: 1995, aired: parseDate("1995-04-05"), want: "1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			if tt.aired.IsValid() {
				ctx = WithSearchAirDate(WithSearchAirDated(ctx, true), tt.aired)
			}
			got, err := LookupTMDBBySearch(ctx, namesakeClient{shows: []tmdb.TvDetailsResponse{first, second}}, model.ContentTypeTvShow, "Slate Harbour", tt.year, tt.episodes, false, true, nil)
			if tt.want == "" {
				require.ErrorIs(t, err, classification.ErrUnmatched)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got.ID)
		})
	}
}

// namesakeRows is the stored catalogue.
type namesakeRows struct {
	search.Search
	rows []model.Content
}

func (b namesakeRows) Content(context.Context, ...query.Option) (r search.ContentResult, _ error) {
	for _, c := range b.rows {
		r.Items = append(r.Items, search.ContentResultItem{Content: c})
	}
	return r, nil
}

// namesakeCounter counts what TMDB is asked, and can fail.
type namesakeCounter struct {
	namesakeClient
	mu       sync.Mutex
	searches int
	details  map[int64]int
	down     bool
}

var errNamesakeDown = errors.New("invented outage")

func (c *namesakeCounter) SearchTv(ctx context.Context, req tmdb.SearchTvRequest) (tmdb.SearchTvResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.searches++
	if c.down {
		return tmdb.SearchTvResponse{}, errNamesakeDown
	}
	return c.namesakeClient.SearchTv(ctx, req)
}

func (c *namesakeCounter) TvDetails(ctx context.Context, req tmdb.TvDetailsRequest) (tmdb.TvDetailsResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.details == nil {
		c.details = make(map[int64]int)
	}
	c.details[req.SeriesID]++
	if c.down {
		return tmdb.TvDetailsResponse{}, errNamesakeDown
	}
	return c.namesakeClient.TvDetails(ctx, req)
}

// The year of an episode is asked first, then its day. "likely" marks a show
// that is only the answer if the day settles nothing.
func TestNamesakeSeriesOnAir(t *testing.T) {
	t.Parallel()
	dates := func(first string, seasons int) []string { return slices.Repeat([]string{first}, seasons) }
	running := func(d tmdb.TvDetailsResponse) tmdb.TvDetailsResponse {
		d.InProduction = true
		return d
	}
	old := func(votes int64) tmdb.TvDetailsResponse {
		return namesakeSeries(1, "1988-02-01", "1999-06-01", votes, dates("1988-02-01", 11)...)
	}
	autumn := func(votes int64) tmdb.TvDetailsResponse {
		return running(namesakeSeries(2, "2020-09-14", "2024-05-01", votes, dates("2020-09-14", 4)...))
	}
	spring := func(votes int64) tmdb.TvDetailsResponse {
		return namesakeSeries(3, "2009-01-05", "2020-05-29", votes, dates("2009-01-05", 11)...)
	}
	alias := namesakeSeries(4, "2001-01-05", "2018-12-01", 900, dates("2001-01-05", 18)...)
	alias.Name, alias.OriginalName = "Slate Harbour Tonight", "Slate Harbour Tonight"
	alias.AlternativeTitles.Results = []tmdb.AlternativeTitle{{Iso3166_1: "US", Title: "Slate Harbour"}}
	ancient := namesakeSeries(5, "1970-01-05", "1973-06-01", 5, dates("1970-01-05", 3)...)
	later := running(namesakeSeries(6, "2022-01-05", "2024-06-01", 5, dates("2022-01-05", 3)...))
	undated := namesakeSeries(7, "2009-01-05", "", 60, dates("2009-01-05", 3)...)
	dormant := running(namesakeSeries(8, "1988-02-01", "1999-06-01", 60, dates("1988-02-01", 11)...))

	const none, likely3 = "", "likely 3"
	for name, tt := range map[string]struct {
		shows            []tmdb.TvDetailsResponse
		aired            string
		stored           string // the answers of the stored rows
		storedDay        string
		live, liveDay    string // and with TMDB
		unstored, unsDay string // and of TMDB alone
		searches         int
	}{
		"ended show, days before the other starts": {[]tmdb.TvDetailsResponse{old(60), autumn(800)}, "2020-09-10", "2", none, "2", none, "2", none, 1},
		"better known ended show, the same days":   {[]tmdb.TvDetailsResponse{old(90000), autumn(40)}, "2020-09-10", "1", none, "2", none, "2", none, 1},
		"alias of an ended show, both ended":       {[]tmdb.TvDetailsResponse{alias, ancient}, "2019-03-05", "4", "4", "4", none, "-", "-", 1},
		"alias of an ended show, the other later":  {[]tmdb.TvDetailsResponse{alias, later}, "2019-03-05", "4", "4", "4", none, "-", "-", 1},
		"ended that spring, episode in autumn":     {[]tmdb.TvDetailsResponse{spring(900), autumn(40)}, "2020-11-02", "3", "3", likely3, "2", likely3, "2", 1},
		"ended that spring, episode before":        {[]tmdb.TvDetailsResponse{spring(900), autumn(40)}, "2020-03-02", "3", "3", likely3, "3", likely3, "3", 1},
		"ended that spring, episode between":       {[]tmdb.TvDetailsResponse{spring(900), autumn(40)}, "2020-07-02", "3", "3", likely3, none, likely3, none, 1},
		"less known, ended that spring, before":    {[]tmdb.TvDetailsResponse{spring(60), autumn(800)}, "2020-03-02", "2", "3", "2", "3", "2", "3", 1},
		"end unknown":                              {[]tmdb.TvDetailsResponse{undated, autumn(800)}, "2020-03-02", "2", none, "2", none, "2", none, 1},
		"in production, but not seen for decades":  {[]tmdb.TvDetailsResponse{dormant, autumn(800)}, "2020-03-02", "2", none, "2", none, "2", none, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			aired := parseDate(tt.aired)
			for _, reversed := range []bool{false, true} {
				shows := slices.Clone(tt.shows)
				if reversed {
					slices.Reverse(shows)
				}
				var rows []model.Content
				for _, d := range shows {
					c, err := tmdb.TvShowDetailsToTvShowModel(d)
					require.NoError(t, err)
					rows = append(rows, c)
				}
				local := NewAdmissionSearch(namesakeRows{rows: rows}, Config{FuzzyMatchEnabled: true})
				answer := func(c model.Content, err error) string {
					if err == nil {
						return c.ID
					}
					require.ErrorIs(t, err, classification.ErrUnmatched)
					if tie := (*AmbiguousTitleError)(nil); errors.As(err, &tie) && tie.Likely != nil {
						return "likely " + tie.Likely.ID
					}
					return none
				}
				year := WithSearchAbstainAmbiguousNoYear(WithSearchAirDated(t.Context(), true), true)
				day := WithSearchAirDate(year, aired)
				counter := &namesakeCounter{namesakeClient: namesakeClient{shows: shows}}
				client := RememberTMDB(counter)
				lookup := func(ctx context.Context, client tmdb.Client, tie *AmbiguousTitleError) (model.Content, error) {
					return LookupTMDBBySearch(ctx, client, model.ContentTypeTvShow, "Slate Harbour", aired.Year, nil, false, true, tie)
				}
				for _, pass := range []struct {
					name                   string
					ctx                    context.Context
					stored, live, unstored string
				}{{"day", day, tt.storedDay, tt.liveDay, tt.unsDay}, {"year", year, tt.stored, tt.live, tt.unstored}, {"day again", day, tt.storedDay, tt.liveDay, tt.unsDay}} {
					c, err := local.ContentBySearch(pass.ctx, model.ContentTypeTvShow, "Slate Harbour", aired.Year)
					var tie *AmbiguousTitleError
					stored := answer(c, err)
					if errors.As(err, &tie) && tie.Likely != nil {
						stored = tie.Likely.ID
					}
					require.Equal(t, pass.stored, stored, "%s, stored, reversed %v", pass.name, reversed)
					if err != nil {
						c, err = lookup(pass.ctx, client, tie)
					}
					require.Equal(t, pass.live, answer(c, err), "%s, live, reversed %v", pass.name, reversed)
					if pass.unstored != "-" {
						c, err = lookup(pass.ctx, client, nil)
						require.Equal(t, pass.unstored, answer(c, err), "%s, not stored, reversed %v", pass.name, reversed)
					}
				}
				require.LessOrEqual(t, counter.searches, tt.searches)
				for id, n := range counter.details {
					require.Equal(t, 1, n, "details of %d", id)
				}
			}
		})
	}
}

// A namesake that started later is no reason to ask TMDB.
func TestNamesakeSearchLaterRival(t *testing.T) {
	t.Parallel()
	older := namesakeSeries(1, "1995-01-01", "", 30, slices.Repeat([]string{"1995-01-01"}, 30)...)
	newer := namesakeSeries(2, "2021-01-01", "", 900, slices.Repeat([]string{"2021-01-01"}, 4)...)
	var rows []model.Content
	for _, d := range []tmdb.TvDetailsResponse{older, newer} {
		c, err := tmdb.TvShowDetailsToTvShowModel(d)
		require.NoError(t, err)
		rows = append(rows, c)
	}
	local := NewAdmissionSearch(namesakeRows{rows: rows}, Config{FuzzyMatchEnabled: true})
	ctx := WithSearchAbstainAmbiguousNoYear(t.Context(), true)

	got, err := local.ContentBySearch(WithSearchEpisodes(ctx, model.Episodes{}.AddEpisode(2016, 5)), model.ContentTypeTvShow, "Slate Harbour", 0)
	require.NoError(t, err)
	require.Equal(t, "1", got.ID)
	got, err = local.ContentBySearch(WithSearchAirDated(ctx, true), model.ContentTypeTvShow, "Slate Harbour", 2016)
	require.NoError(t, err)
	require.Equal(t, "1", got.ID)
}

func TestNamesakeAiredAt(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		first, last      string
		running          bool
		day              string
		possible, proven bool
	}{
		{"2009-01-05", "2020-05-29", false, "2020-03-02", true, true},
		{"2009-01-05", "2020-05-29", false, "2020-05-30", true, true}, // time zones
		{"2009-01-05", "2020-05-29", false, "2020-05-31", false, false},
		{"2009-01-05", "2020-05-29", false, "2009-01-03", false, false},
		{"2009-01-05", "", false, "2020-03-02", true, false},
		{"2009-01-05", "", true, "2020-03-02", true, true},
		{"2009-01-05", "2019-12-20", true, "2020-03-02", true, true},
		{"2009-01-05", "2012-12-20", true, "2020-03-02", true, false},
		{"", "", true, "2020-03-02", false, false},
	} {
		d, day := namesakeSeries(1, tt.first, tt.last, 10), parseDate(tt.day)
		d.InProduction = tt.running
		require.Equal(t, tt.possible, onAirAt(d, int(day.Year), day), "%+v", tt)
		require.Equal(t, tt.proven, airedAt(d, int(day.Year), day), "%+v", tt)
	}
}

// Failures are not remembered, and leave the caller the stored answer.
func TestNamesakeSearchOutage(t *testing.T) {
	t.Parallel()
	counter := &namesakeCounter{namesakeClient: namesakeClient{shows: []tmdb.TvDetailsResponse{namesakeSeries(1, "1990-01-01", "1995-01-01", 400, "1990-01-01")}}, down: true}
	client := RememberTMDB(counter)
	ask := func() (model.Content, error) {
		return LookupTMDBBySearch(WithSearchAirDated(t.Context(), true), client, model.ContentTypeTvShow, "Slate Harbour", 1993, nil, false, true, nil)
	}
	_, err := ask()
	require.ErrorIs(t, err, errNamesakeDown)
	require.NotErrorIs(t, err, classification.ErrUnmatched)
	counter.down = false
	got, err := ask()
	require.NoError(t, err)
	require.Equal(t, "1", got.ID)
}

// The details of a work may no longer have the title that the search gave.
func TestNamesakeCountryTitle(t *testing.T) {
	t.Parallel()
	q := tmdbTitleQuery{title: "Slate Harbour"}
	require.True(t, q.hasTitle(model.Content{Title: "Slate Harbour!"}))
	require.True(t, q.hasTitle(model.Content{Title: "Other", Attributes: []model.ContentAttribute{{Key: model.AltTitleAttributePrefix + "0", Value: "Slate Harbour"}}}))
	require.False(t, q.hasTitle(model.Content{Title: "Slate Harbours"}))
	require.False(t, q.hasTitle(model.Content{}))
	require.False(t, tmdbTitleQuery{}.hasTitle(model.Content{}))

	// A near miss does not pass for the work of the country.
	ctx := WithSearchCountryOnly(t.Context(), "GB")
	films := []namesakeFilm{{id: 1, title: "Amber Quarries", searched: "2015-01-01", released: "2015-01-01", votes: 60, country: "GB"}}
	_, err := LookupTMDBBySearch(ctx, namesakeClient{films: films}, model.ContentTypeMovie, "Amber Quarry", 2015, nil, false, true, nil)
	require.ErrorIs(t, err, classification.ErrUnmatched)
}

func TestNamesakeSeasonYearPenalty(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ year, premiere, season, want int }{
		{0, 2021, 2016, incompatibleYearPenalty},
		{0, 2021, 2020, 1},
		{0, 2021, 2021, 0},
		{0, 1995, 2016, 0},
		{0, 0, 2016, 0},
		{0, 2021, 3, 0},
		{2021, 2021, 2016, 0},
		{2018, 2014, 5, 1},
	} {
		require.Equal(t, tt.want, seriesYearPenalty(tt.year, tt.premiere, tt.season, false), "%+v", tt)
	}
}

func TestNamesakePremieredAfter(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		premiere, aired string
		want            bool
	}{
		{"2020-09-14", "2020-03-02", true},
		{"2020-09-14", "2020-09-12", true},
		{"2020-09-14", "2020-09-13", false}, // time zones
		{"2020-09-14", "2020-09-14", false},
		{"2020-01-01", "2019-12-31", false},
		{"", "2020-09-14", false},
		{"2020", "2019-09-14", false},
		{"2020-09-14", "", false},
	} {
		require.Equal(t, tt.want, PremieredAfter(parseDate(tt.premiere), parseDate(tt.aired)), "%+v", tt)
	}
}

func TestNamesakeEpisodeTitles(t *testing.T) {
	t.Parallel()
	tie := &AmbiguousTitleError{tied: []model.Content{
		{ID: "1", Title: "Slate Harbour"}, {ID: "2", Title: "Slate Harbour"},
	}}
	for title, settles := range map[string]bool{
		"The Brass Lighthouse": true,
		"Chapter Thirteen":     false,
		"Episode Thirteen":     false,
		"Chapter of Glass":     true,
	} {
		client := namesakeClient{episodes: map[int64]string{1: "Elsewhere Again", 2: title}}
		got, err := tie.SettleByEpisode(t.Context(), client, model.Episodes{}.AddEpisode(1, 13), "Slate.Harbour.S01E13."+title+".1080p")
		require.Equal(t, settles, err == nil, "%s: %v", title, err)
		if settles {
			require.Equal(t, "2", got.ID)
		}
	}
}
