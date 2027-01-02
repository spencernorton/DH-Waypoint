package admission

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/animedb"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	"github.com/stretchr/testify/require"
)

// namesakeWork is an invented film or show, both as a stored row and as TMDB
// lists it.
type namesakeWork struct {
	id           int64
	title        string
	first, last  string // release or air dates
	running      bool
	countries    []string
	seasons      int
	votes        int64
	aliases      []string
	notStored    bool
	deleted      bool   // from TMDB
	storedFirst  string // if the stored date differs; "none" if it has none
	seasonDates  map[int]string
	searchedDate string // if the search result has another date
}

func (w namesakeWork) row(ct model.ContentType) model.Content {
	c := model.Content{
		Type: ct, Source: model.SourceTmdb, ID: strconv.FormatInt(w.id, 10), Title: w.title,
		VoteCount: model.NewNullUint(uint(w.votes)), Popularity: model.NewNullFloat32(float32(w.votes) / 10),
	}
	first := w.first
	if w.storedFirst != "" {
		first = w.storedFirst
	}
	if d, err := model.NewDateFromIsoString(first); err == nil {
		c.ReleaseDate, c.ReleaseYear = d, d.Year
	}
	if w.seasons > 0 {
		c.Attributes = append(c.Attributes,
			model.ContentAttribute{Source: model.SourceTmdb, Key: tmdb.AttrKeyNumberOfSeasons, Value: strconv.Itoa(w.seasons)},
			model.ContentAttribute{Source: model.SourceTvdb, Key: "id", Value: "9" + c.ID})
	}
	for i, a := range w.aliases {
		c.Attributes = append(c.Attributes, model.ContentAttribute{
			Source: model.SourceTmdb, Key: model.AltTitleAttributePrefix + strconv.Itoa(i), Value: a,
		})
	}
	return c
}

type namesakeBackend struct {
	search.Search
	items []search.ContentResultItem
}

func (b namesakeBackend) Content(context.Context, ...query.Option) (search.ContentResult, error) {
	var r search.ContentResult
	r.Items = slices.Clone(b.items)
	return r, nil
}

type namesakeLocal struct {
	classifier.LocalSearch
	rows []model.Content
}

func (l namesakeLocal) ContentByID(_ context.Context, ref model.ContentRef) (model.Content, error) {
	for _, c := range l.rows {
		if c.Ref() == ref {
			return c, nil
		}
	}
	return model.Content{}, classification.ErrUnmatched
}

type namesakeTMDBClient struct {
	tmdb.Client
	works    []namesakeWork
	down     bool
	searches atomic.Int32
}

var errNamesakeTMDBDown = errors.New("invented outage")

func (w namesakeWork) searchDate() string {
	if w.searchedDate != "" {
		return w.searchedDate
	}
	return w.first
}

func (c *namesakeTMDBClient) SearchMovie(context.Context, tmdb.SearchMovieRequest) (r tmdb.SearchMovieResponse, _ error) {
	c.searches.Add(1)
	if c.down {
		return r, errNamesakeTMDBDown
	}
	for _, w := range c.works {
		if !w.deleted {
			r.Results = append(r.Results, tmdb.SearchMovieResult{ID: w.id, Title: w.title, OriginalTitle: w.title, ReleaseDate: w.searchDate(), VoteCount: w.votes})
		}
	}
	return r, nil
}

func (c *namesakeTMDBClient) SearchTv(context.Context, tmdb.SearchTvRequest) (r tmdb.SearchTvResponse, _ error) {
	c.searches.Add(1)
	if c.down {
		return r, errNamesakeTMDBDown
	}
	for _, w := range c.works {
		if !w.deleted {
			r.Results = append(r.Results, tmdb.SearchTvResult{ID: w.id, Name: w.title, OriginalName: w.title, FirstAirDate: w.searchDate(), OriginCountry: w.countries, VoteCount: w.votes})
		}
	}
	return r, nil
}

func (c *namesakeTMDBClient) work(id int64) (namesakeWork, error) {
	if c.down {
		return namesakeWork{}, errNamesakeTMDBDown
	}
	for _, w := range c.works {
		if w.id == id && !w.deleted {
			return w, nil
		}
	}
	return namesakeWork{}, tmdb.ErrNotFound
}

func (c *namesakeTMDBClient) MovieDetails(_ context.Context, req tmdb.MovieDetailsRequest) (tmdb.MovieDetailsResponse, error) {
	w, err := c.work(req.ID)
	d := tmdb.MovieDetailsResponse{ID: w.id, Title: w.title, OriginalTitle: w.title, ReleaseDate: w.first, VoteCount: w.votes}
	for _, a := range w.aliases {
		d.AlternativeTitles.Titles = append(d.AlternativeTitles.Titles, tmdb.AlternativeTitle{Iso3166_1: "US", Title: a})
	}
	for _, iso := range w.countries {
		d.ProductionCountries = append(d.ProductionCountries, struct {
			Iso3166_1 string `json:"iso_3166_1"`
			Name      string `json:"name"`
		}{Iso3166_1: iso})
	}
	return d, err
}

func (c *namesakeTMDBClient) TvDetails(_ context.Context, req tmdb.TvDetailsRequest) (tmdb.TvDetailsResponse, error) {
	w, err := c.work(req.SeriesID)
	d := tmdb.TvDetailsResponse{
		ID: w.id, Name: w.title, OriginalName: w.title, FirstAirDate: w.first, LastAirDate: w.last,
		InProduction: w.running, OriginCountry: w.countries, NumberOfSeasons: w.seasons, VoteCount: w.votes,
	}
	d.ExternalIDs.TVDBID = 9000 + w.id
	for _, a := range w.aliases {
		d.AlternativeTitles.Results = append(d.AlternativeTitles.Results, tmdb.AlternativeTitle{Iso3166_1: "US", Title: a})
	}
	for n := 1; n <= w.seasons; n++ {
		d.Seasons = append(d.Seasons, struct {
			AirDate      string `json:"air_date"`
			EpisodeCount int    `json:"episode_count"`
			ID           int64  `json:"id"`
			Name         string `json:"name"`
			Overview     string `json:"overview"`
			PosterPath   string `json:"poster_path"`
			SeasonNumber int    `json:"season_number"`
		}{SeasonNumber: n, EpisodeCount: 20, AirDate: w.seasonDates[n]})
	}
	return d, err
}

func (*namesakeTMDBClient) TvSeason(context.Context, tmdb.TvSeasonRequest) (tmdb.TvSeasonResponse, error) {
	return tmdb.TvSeasonResponse{}, tmdb.ErrNotFound
}

func namesakeMapper(ct model.ContentType, live bool, works []namesakeWork) (*VideoCatalogMapper, *namesakeTMDBClient) {
	local := namesakeLocal{}
	var items []search.ContentResultItem
	for _, w := range works {
		if !w.notStored {
			c := w.row(ct)
			local.rows = append(local.rows, c)
			items = append(items, search.ContentResultItem{Content: c})
		}
	}
	local.LocalSearch = classifier.NewAdmissionSearch(namesakeBackend{items: items}, classifier.Config{FuzzyMatchEnabled: true})
	client := &namesakeTMDBClient{works: works}
	return &VideoCatalogMapper{Local: local, TMDB: client, AllowLiveTMDB: live}, client
}

const (
	namesakeFilm = model.ContentTypeMovie
	namesakeShow = model.ContentTypeTvShow
)

func TestNamesakeMapper(t *testing.T) {
	t.Parallel()

	// Two shows of one name: one ended before the other began.
	daily := []namesakeWork{
		{id: 11, title: "Lantern Desk", first: "1988-02-01", last: "1999-06-01", seasons: 11, votes: 900},
		{id: 12, title: "Lantern Desk", first: "2014-09-01", last: "2030-01-01", running: true, seasons: 12, votes: 40},
	}
	// A revival that started in the year its predecessor ended.
	revival := []namesakeWork{
		{id: 21, title: "Harbour Quiz", first: "2009-01-05", last: "2020-05-29", seasons: 11, votes: 60},
		{id: 22, title: "Harbour Quiz", first: "2020-09-14", last: "2024-05-01", running: true, seasons: 4, votes: 800},
	}
	closeRevival := slices.Clone(revival)
	closeRevival[0].votes = 700
	knownRevival := []namesakeWork{
		{id: 21, title: "Harbour Quiz", first: "2009-01-05", last: "2020-05-29", seasons: 11, votes: 900},
		{id: 22, title: "Harbour Quiz", first: "2020-09-14", last: "2024-05-01", running: true, seasons: 4, votes: 40},
	}
	// The newer show starts two decades after the other ended.
	longGone := []namesakeWork{
		{id: 26, title: "Harbour Quiz", first: "1988-02-01", last: "1999-06-01", seasons: 11, votes: 60},
		{id: 22, title: "Harbour Quiz", first: "2020-09-14", last: "2024-05-01", running: true, seasons: 4, votes: 800},
	}
	aliased := namesakeWork{id: 27, title: "Harbour Quiz Tonight", first: "2001-01-05", last: "2018-12-01", seasons: 18, votes: 900, aliases: []string{"Harbour Quiz"}}
	regional := []namesakeWork{
		{id: 31, title: "Velvet Foundry", first: "2018-03-01", last: "2022-03-01", countries: []string{"US"}, seasons: 5, votes: 4000},
		{id: 32, title: "Velvet Foundry", first: "2018-01-01", last: "2020-03-01", countries: []string{"GB"}, seasons: 3, votes: 90},
	}
	films := []namesakeWork{
		{id: 41, title: "Copper Orchard", first: "2016-05-01", countries: []string{"US"}, votes: 9000},
		{id: 42, title: "Copper Orchard", first: "2016-08-01", countries: []string{"GB", "IE"}, votes: 120},
	}
	titled := []namesakeWork{
		{id: 51, title: "Marble Inlet", first: "2005-01-01", seasons: 9, votes: 5000},
		{id: 52, title: "Marble Inlet (UK)", first: "2001-01-01", seasons: 2, votes: 900},
	}
	yearSeason := []namesakeWork{
		{id: 61, title: "Granite Rally", first: "1995-01-01", running: true, seasons: 30, votes: 30},
		{id: 62, title: "Granite Rally", first: "2021-01-01", running: true, seasons: 4, votes: 900},
	}
	only := func(w namesakeWork) []namesakeWork { return []namesakeWork{w} }

	for _, tt := range []struct {
		name    string
		ct      model.ContentType
		release string
		works   []namesakeWork
		offline string // the expected id without TMDB
		live    string // and with it
	}{
		{"dated episode goes to the show on air", namesakeShow, "Lantern.Desk.2019.03.05.720p.WEB.x264-NONE", daily, "11", "12"},
		{"dated episode before a revival", namesakeShow, "Harbour.Quiz.2020.03.02.720p.WEB.x264-NONE", revival, "21", "21"},
		{"dated episode after a revival", namesakeShow, "Harbour.Quiz.2020.11.02.720p.WEB.x264-NONE", revival, "22", "22"},
		{"close namesakes, before the revival", namesakeShow, "Harbour.Quiz.2020.03.02.720p.WEB.x264-NONE", closeRevival, "21", "21"},
		{"close namesakes, after the revival", namesakeShow, "Harbour.Quiz.2020.11.02.720p.WEB.x264-NONE", closeRevival, "", "22"},
		{"days before a revival, the other long gone", namesakeShow, "Harbour.Quiz.2020.09.10.720p.WEB.x264-NONE", longGone, "22", "22"},
		{"better known show that ended that year", namesakeShow, "Harbour.Quiz.2020.11.02.720p.WEB.x264-NONE", knownRevival, "21", "22"},
		{"better known show, before it ended", namesakeShow, "Harbour.Quiz.2020.03.02.720p.WEB.x264-NONE", knownRevival, "21", "21"},
		{"better known show, between the two", namesakeShow, "Harbour.Quiz.2020.07.02.720p.WEB.x264-NONE", knownRevival, "21", "21"},
		{"alias of an ended show, the other ended too", namesakeShow, "Harbour.Quiz.2019.03.05.720p.WEB.x264-NONE",
			[]namesakeWork{aliased, {id: 28, title: "Harbour Quiz", first: "1970-01-05", last: "1973-06-01", seasons: 3, votes: 5}}, "27", "27"},
		{"alias of an ended show, the other later", namesakeShow, "Harbour.Quiz.2019.03.05.720p.WEB.x264-NONE",
			[]namesakeWork{aliased, {id: 29, title: "Harbour Quiz", first: "2022-01-05", running: true, seasons: 3, votes: 5}}, "27", "27"},
		{"an early episode of the only show", namesakeShow, "Harbour.Quiz.2020.03.02.720p.WEB.x264-NONE", revival[1:], "22", "22"},
		{"a dated episode of a deleted show", namesakeShow, "Harbour.Quiz.2018.03.02.720p.WEB.x264-NONE",
			only(namesakeWork{id: 23, title: "Harbour Quiz", first: "2009-01-05", seasons: 11, votes: 60, deleted: true}), "23", "23"},

		{"a dated episode of the better known, deleted show", namesakeShow, "Harbour.Quiz.2018.03.02.720p.WEB.x264-NONE", []namesakeWork{
			{id: 24, title: "Harbour Quiz", first: "2009-01-05", seasons: 11, votes: 900, deleted: true},
			{id: 25, title: "Harbour Quiz", first: "2015-01-05", running: true, seasons: 4, votes: 50},
		}, "24", "24"},

		{"show of the named country", namesakeShow, "Velvet Foundry (UK) S02E03 1080p WEB x264-NONE", regional, "31", "32"},
		{"show of the named country, dots", namesakeShow, "Velvet.Foundry.(UK).S02E03.1080p.WEB.x264-NONE", regional, "31", "32"},
		{"season that the show of the country lacks", namesakeShow, "Velvet Foundry (UK) S05E03 1080p WEB x264-NONE", regional, "31", "31"},
		{"dated episode before the show of the country", namesakeShow, "Velvet Foundry (UK) 2017.03.05 1080p WEB x264-NONE",
			append([]namesakeWork{{id: 33, title: "Velvet Foundry", first: "2003-03-01", running: true, seasons: 15, votes: 300}}, regional...), "33", "33"},
		{"show of the country, better known by an alias", namesakeShow, "Velvet Foundry (UK) S02E03 1080p WEB x264-NONE", []namesakeWork{
			{id: 34, title: "Foundry of Velvet and Ash", first: "2010-01-01", countries: []string{"GB"}, seasons: 5, votes: 8000, aliases: []string{"Velvet Foundry"}},
			{id: 35, title: "Velvet Foundry", first: "2012-01-01", countries: []string{"GB"}, seasons: 2, votes: 2},
		}, "34", "34"},
		{"show without a named country", namesakeShow, "Velvet Foundry S02E03 1080p WEB x264-NONE", regional, "31", "31"},
		{"country unknown to TMDB", namesakeShow, "Velvet Foundry (AU) S02E03 1080p WEB x264-NONE", regional, "31", "31"},
		{"country absent from the details", namesakeShow, "Marble Inlet (US) S02E03 1080p WEB x264-NONE", titled[:1], "51", "51"},
		{"country in the catalogue title", namesakeShow, "Marble Inlet (UK) S02E03 1080p WEB x264-NONE", titled, "52", "52"},
		{"film of the named country", namesakeFilm, "Copper Orchard (UK) 2016 1080p BluRay x264-NONE", films, "41", "42"},
		{"edition after the year", namesakeFilm, "Copper Orchard 2016 (UK) 1080p BluRay x264-NONE", films, "41", "41"},
		{"film of the named country, brackets", namesakeFilm, "Copper Orchard [UK] (2016) 1080p BluRay x264-NONE", films, "41", "42"},
		{"film whose country TMDB does not list", namesakeFilm, "Copper Orchard (UK) 2016 1080p BluRay x264-NONE",
			only(namesakeWork{id: 46, title: "Copper Orchard", first: "2016-05-01", votes: 300}), "46", "46"},
		{"film of no such country", namesakeFilm, "Copper Orchard (NZ) 2016 1080p BluRay x264-NONE", films, "41", "41"},

		{"year season before the newer show", namesakeShow, "Granite.Rally.S2016E05.720p.WEB.x264-NONE", yearSeason, "61", "61"},
		{"year season of the newer show", namesakeShow, "Granite.Rally.S2023E05.720p.WEB.x264-NONE", yearSeason, "62", "62"},
		{"year season of a show without dates", namesakeShow, "Granite.Rally.S2016E05.720p.WEB.x264-NONE",
			only(namesakeWork{id: 63, title: "Granite Rally", seasons: 4, votes: 900}), "63", "63"},
		{"winter season starting the next year", namesakeShow, "Granite.Rally.S2020E05.720p.WEB.x264-NONE", yearSeason[1:], "62", "62"},

		{"explicit id of a later show", namesakeShow, "Granite Rally 2012 S01E02 {tmdb-62} 720p WEB x264-NONE", yearSeason, "61", "61"},
		{"explicit id of a later show, year season", namesakeShow, "Granite Rally S2016E05 {tmdb-62} 720p WEB x264-NONE", yearSeason, "61", "61"},
		{"explicit id two years off", namesakeShow, "Granite Rally 2019 S01E02 {tmdb-62} 720p WEB x264-NONE", yearSeason, "62", "62"},
		{"explicit id, the year of a dated episode fits", namesakeShow, "Harbour Quiz 2020.03.02 {tmdb-22} 720p WEB x264-NONE", revival, "22", "22"},
		{"explicit id, a dated episode years before", namesakeShow, "Harbour Quiz 2017.03.02 {tmdb-22} 720p WEB x264-NONE", revival, "21", "21"},
		{"explicit id of an older show", namesakeShow, "Granite Rally 2023 S29E02 {tmdb-61} 720p WEB x264-NONE", yearSeason, "61", "61"},
		{"explicit id of a show without dates", namesakeShow, "Granite Rally 2012 S01E02 {tmdb-63} 720p WEB x264-NONE",
			only(namesakeWork{id: 63, title: "Granite Rally", seasons: 4, votes: 900}), "63", "63"},

		{"season that aired after a pause", namesakeShow, "Granite Rally 2023 S03E02 720p WEB x264-NONE",
			only(namesakeWork{id: 64, title: "Granite Rally", first: "2012-01-01", running: true, seasons: 3, votes: 90, seasonDates: map[int]string{3: "2023-02-01"}}), "64", "64"},
		{"pack of several seasons", namesakeShow, "Granite Rally S01-S03 720p WEB x264-NONE",
			only(namesakeWork{id: 64, title: "Granite Rally", first: "2012-01-01", running: true, seasons: 3, votes: 90}), "64", "64"},

		{"remake", namesakeFilm, "Copper Orchard 2016 1080p BluRay x264-NONE",
			[]namesakeWork{films[0], {id: 43, title: "Copper Orchard", first: "1961-05-01", votes: 20000}}, "41", "41"},
		{"deleted film", namesakeFilm, "Copper Orchard 2016 1080p BluRay x264-NONE",
			only(namesakeWork{id: 44, title: "Copper Orchard", first: "2016-05-01", votes: 9, deleted: true}), "44", "44"},
		{"film known by an alias", namesakeFilm, "Copper Orchard 2016 1080p BluRay x264-NONE",
			only(namesakeWork{id: 45, title: "Kupfergarten", first: "2016-05-01", votes: 300, aliases: []string{"Copper Orchard"}}), "45", "45"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for live, want := range map[bool]string{false: tt.offline, true: tt.live} {
				m, _ := namesakeMapper(tt.ct, live, tt.works)
				got, err := m.Map(t.Context(), MapCandidate{ContentType: tt.ct, Torrent: model.Torrent{Name: tt.release}})
				if want == "" {
					require.ErrorIs(t, err, classification.ErrUnmatched, "live %v: %+v", live, got.Content)
					continue
				}
				require.NoError(t, err, "live %v", live)
				require.Equal(t, want, got.Content.ID, "live %v: %s", live, got.Strategy)
			}
		})
	}
}

// An outage must not cost a name the answer that the stored catalogue gives.
func TestNamesakeMapperSurvivesTMDBOutage(t *testing.T) {
	t.Parallel()
	works := []namesakeWork{
		{id: 71, title: "Lantern Desk", first: "1988-02-01", countries: []string{"US"}, seasons: 11, votes: 900},
		{id: 72, title: "Lantern Desk", first: "2014-09-01", countries: []string{"GB"}, seasons: 12, votes: 40},
	}
	m, client := namesakeMapper(namesakeShow, true, works)
	client.down = true
	for _, release := range []string{
		"Lantern.Desk.2019.03.05.720p.WEB.x264-NONE",
		"Lantern.Desk.S2019E05.720p.WEB.x264-NONE",
	} {
		got, err := m.Map(t.Context(), MapCandidate{ContentType: namesakeShow, Torrent: model.Torrent{Name: release}})
		require.NoError(t, err, release)
		require.Equal(t, "71", got.Content.ID, release)
	}
}

// Episodes of one year share a search unless the day matters.
func TestNamesakeMapperSharesDatedSearches(t *testing.T) {
	t.Parallel()
	m, client := namesakeMapper(namesakeShow, true, []namesakeWork{
		{id: 81, title: "Lantern Desk", first: "1988-02-01", last: "1999-06-01", seasons: 11, votes: 900, notStored: true},
		{id: 82, title: "Lantern Desk", first: "2014-09-01", running: true, seasons: 12, votes: 400, notStored: true},
	})
	for _, day := range []string{"03.05", "03.06", "11.20"} {
		got, err := m.Map(t.Context(), MapCandidate{ContentType: namesakeShow, Torrent: model.Torrent{Name: "Lantern.Desk.2019." + day + ".720p.WEB.x264-NONE"}})
		require.NoError(t, err)
		require.Equal(t, "82", got.Content.ID)
	}
	require.EqualValues(t, 1, client.searches.Load())
}

// The order in which the days of a year arrive changes no answer, and costs no
// further search.
func TestNamesakeMapperDayOrder(t *testing.T) {
	t.Parallel()
	works := []namesakeWork{
		{id: 83, title: "Lantern Desk", first: "2009-01-05", last: "2020-05-29", seasons: 11, votes: 900},
		{id: 84, title: "Lantern Desk", first: "2020-09-14", last: "2024-05-01", running: true, seasons: 4, votes: 40},
	}
	days := []struct{ day, want string }{{"03.02", "83"}, {"07.02", "83"}, {"11.02", "84"}, {"11.03", "84"}}
	for range days {
		days = append(days[1:], days[0])
		for _, reversed := range []bool{false, true} {
			order := slices.Clone(days)
			if reversed {
				slices.Reverse(order)
			}
			m, client := namesakeMapper(namesakeShow, true, works)
			for _, d := range order {
				got, err := m.Map(t.Context(), MapCandidate{ContentType: namesakeShow, Torrent: model.Torrent{Name: "Lantern.Desk.2020." + d.day + ".720p.WEB.x264-NONE"}})
				require.NoError(t, err)
				require.Equal(t, d.want, got.Content.ID, "%s in %v", d.day, order)
			}
			require.EqualValues(t, 1, client.searches.Load())
		}
	}
}

// A namesake that started years later needs no search.
func TestNamesakeMapperLaterRivalStaysLocal(t *testing.T) {
	t.Parallel()
	m, client := namesakeMapper(namesakeShow, true, []namesakeWork{
		{id: 85, title: "Lantern Desk", first: "1995-01-01", running: true, seasons: 30, votes: 30},
		{id: 86, title: "Lantern Desk", first: "2021-01-01", running: true, seasons: 4, votes: 900},
	})
	for _, release := range []string{"Lantern.Desk.S2016E05.720p.WEB.x264-NONE", "Lantern.Desk.2016.03.05.720p.WEB.x264-NONE"} {
		got, err := m.Map(t.Context(), MapCandidate{ContentType: namesakeShow, Torrent: model.Torrent{Name: release}})
		require.NoError(t, err, release)
		require.Equal(t, "85", got.Content.ID, release)
	}
	require.Zero(t, client.searches.Load())
}

func TestNamesakeMapperSplitsCountry(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ in, title, country string }{
		{"Velvet Foundry (UK)", "Velvet Foundry", "GB"},
		{"Velvet Foundry [USA]", "Velvet Foundry", "US"},
		{"Velvet Foundry [US ] (", "Velvet Foundry", "US"},
		{"Velvet Foundry (AU)", "Velvet Foundry", "AU"},
		{"Velvet Foundry (us)", "", ""},
		{"Velvet Foundry (UKR)", "", ""},
		{"Velvet Foundry UK", "", ""},
		{"Velvet (UK) Foundry", "", ""},
		{"(UK)", "", ""},
		{"", "", ""},
	} {
		title, country := splitCountry(tt.in)
		require.Equal(t, [2]string{tt.title, tt.country}, [2]string{title, country}, tt.in)
	}
}

func TestNamesakeCountryRespectsCuratedTitle(t *testing.T) {
	const title = "Ember Hollow"
	works := []namesakeWork{{id: 81, title: "Another Coast", aliases: []string{title}, countries: []string{"US"}, seasons: 2, first: "2018-01-05", running: true, votes: 500}}
	observed := MapCandidate{ContentType: namesakeShow, Torrent: model.Torrent{Name: title + " (US) S01E02 1080p WEB"}}
	reading := parsers.Reading{Title: title, Country: "US"}
	m, client := namesakeMapper(namesakeShow, true, works)
	r := animedb.NewSeedResolver()
	m.AnimeResolver = r
	// A cached network answer must not outlive the local exclusion.
	c, _, err := m.resolveCountry(t.Context(), observed, reading)
	require.NoError(t, err)
	require.Equal(t, "81", c.ID)
	lookups := client.searches.Load()
	r.Swap([]animedb.Alias{{Normalized: animedb.Normalize(title), Display: title, Adult: true}})
	_, _, err = m.resolveCountry(t.Context(), observed, reading)
	require.ErrorIs(t, err, classification.ErrUnmatched)
	require.Equal(t, lookups, client.searches.Load())
	_, err = m.Map(t.Context(), observed)
	require.ErrorIs(t, err, classification.ErrUnmatched)
}
