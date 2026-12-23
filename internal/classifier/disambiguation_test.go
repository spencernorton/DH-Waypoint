package classifier

import (
	"context"
	"strconv"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	tmdb_mocks "github.com/spencernorton/DH-Waypoint/internal/tmdb/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type stubContentBackend struct {
	search.Search
	items []search.ContentResultItem
}

func (s stubContentBackend) Content(_ context.Context, _ ...query.Option) (search.ContentResult, error) {
	return search.ContentResult{Items: s.items}, nil
}

func tvDetailsFixture(id int64, name, firstAir string, numSeasons int, seasonEps map[int]int, pop float32, votes int64) tmdb.TvDetailsResponse {
	d := tmdb.TvDetailsResponse{
		ID:              id,
		Name:            name,
		OriginalName:    name,
		FirstAirDate:    firstAir,
		NumberOfSeasons: numSeasons,
		Popularity:      pop,
		VoteCount:       votes,
	}
	for sNum, epCnt := range seasonEps {
		d.Seasons = append(d.Seasons, struct {
			AirDate      string `json:"air_date"`
			EpisodeCount int    `json:"episode_count"`
			ID           int64  `json:"id"`
			Name         string `json:"name"`
			Overview     string `json:"overview"`
			PosterPath   string `json:"poster_path"`
			SeasonNumber int    `json:"season_number"`
		}{
			SeasonNumber: sNum,
			EpisodeCount: epCnt,
		})
	}
	return d
}

func TestShortTitlePrecisionGate_BlocksDifferentShowEvenWhenFuzzyDisabled(t *testing.T) {
	t.Parallel()

	negatives := []struct {
		query string
		cand  string
	}{
		{"Drifter", "Home Drifter"}, // distance 5 on 7-char title, different first token
		{"Solitude", "Home Solitude"},
		{"Vex", "Vexation"},  // distance 5 on 3-char title
		{"Pulse", "Pulsing"}, // distance 3 > scaled threshold(1)
	}

	for _, tc := range negatives {
		for _, fuzzy := range []bool{false, true} {
			_, ok := runFuzzyMatch(t, tc.query, 0, []matchItem{{titles: []string{tc.cand}, year: 2017}}, fuzzy)
			assert.False(t, ok, "fuzzy=%v: %q must NOT attach to %q", fuzzy, tc.query, tc.cand)
		}
	}

	// Exact normalized title beats a 1-edit plural candidate within compatible year.
	items := []matchItem{
		{titles: []string{"LongVoyagers"}, year: 2020},
		{titles: []string{"LongVoyager"}, year: 2019},
	}
	got, ok := runFuzzyMatch(t, "LongVoyager", 2020, items, true)
	require.True(t, ok)
	assert.Equal(t, []string{"LongVoyager"}, got.titles)
}

func TestTVShowDisambiguation_LocalFallthroughAndTMDBSeasonFeasibility(t *testing.T) {
	t.Parallel()

	// Local DB initially contains two wrong candidates that used to trap "Drifter.S11E01":
	// 1) "Home Drifter" (2017, different first token, edit distance 5)
	// 2) "Drifter" (2023, 1-season homonym cached earlier)
	homeDrifter := model.Content{
		Type:        model.ContentTypeTvShow,
		Source:      model.SourceTmdb,
		ID:          "74001",
		Title:       "Home Drifter",
		ReleaseYear: 2017,
		Popularity:  model.NewNullFloat32(25.0),
	}
	shortHomonym, err := tmdb.TvShowDetailsToTvShowModel(
		tvDetailsFixture(231001, "Drifter", "2023-03-01", 1, map[int]int{1: 6}, 120.0, 4000),
	)
	require.NoError(t, err)

	local := NewLocalSearch(stubContentBackend{
		items: []search.ContentResultItem{
			{Content: homeDrifter},
			{Content: shortHomonym},
		},
	}, Config{FuzzyMatchEnabled: false})

	tmdbClient := tmdb_mocks.NewClient(t)
	anyCtx := mock.MatchedBy(func(ctx any) bool {
		_, ok := ctx.(context.Context)
		return ok
	})

	// Even if TMDB returns the 1-season 2023 homonym FIRST with more votes and
	// higher transient popularity, requesting S11E01 must probe TvDetails, reject the 1-season
	// homonym, and attach the 11-season 2015 flagship series (ID 63001).
	tmdbClient.On("SearchTv", anyCtx, tmdb.SearchTvRequest{
		Query:        "Drifter",
		IncludeAdult: true,
	}).Return(tmdb.SearchTvResponse{
		Results: []tmdb.SearchTvResult{
			{ID: 231001, Name: "Drifter", OriginalName: "Drifter", FirstAirDate: "2023-03-01", Popularity: 120.0, VoteCount: 4000},
			{ID: 63001, Name: "Drifter", OriginalName: "Drifter", FirstAirDate: "2015-06-18", Popularity: 85.0, VoteCount: 510},
		},
	}, nil).Once()

	tmdbClient.On("TvDetails", anyCtx, tmdb.TvDetailsRequest{
		SeriesID:         231001,
		AppendToResponse: []string{"external_ids", "alternative_titles", "translations"},
	}).Return(tvDetailsFixture(231001, "Drifter", "2023-03-01", 1, map[int]int{1: 6}, 120.0, 4000), nil).Once()

	tmdbClient.On("TvDetails", anyCtx, tmdb.TvDetailsRequest{
		SeriesID:         63001,
		AppendToResponse: []string{"external_ids", "alternative_titles", "translations"},
	}).Return(tvDetailsFixture(63001, "Drifter", "2015-06-18", 11, map[int]int{11: 12}, 85.0, 510), nil).Once()

	comp := compiler{
		options: []compilerOption{
			compilerFeatures(defaultFeatures),
			celEnvOption,
		},
		dependencies: dependencies{
			search:                local,
			tmdbClient:            tmdbClient,
			singleEpisodeMaxBytes: 4 * testGiB,
		},
	}
	source, err := yamlSourceProvider{rawSourceProvider: coreSourceProvider{}}.source()
	require.NoError(t, err)
	runner, err := comp.Compile(source)
	require.NoError(t, err)

	res, err := runner.Run(context.Background(), "default", Flags{}, model.Torrent{
		Name:        "Drifter.S11E01.1080p.WEB.h264.mkv",
		FilesStatus: model.FilesStatusSingle,
		Extension:   model.NewNullString("mkv"),
		Size:        uint(900 * 1024 * 1024),
	})
	require.NoError(t, err)
	require.NotNil(t, res.Content)
	assert.Equal(t, strconv.Itoa(63001), res.Content.ID)
	assert.Equal(t, model.Year(2015), res.Content.ReleaseYear)
	assert.Equal(t, model.Episodes{11: {1: {}}}, res.Episodes)
}

// A stored show stands on its own only if its data, and that of every namesake,
// is current. Otherwise TMDB is asked, with the stored one as the fallback.
func TestAdmissionLocalShowNeedsCurrentData(t *testing.T) {
	show := func(id, seasons string, votes uint) search.ContentResultItem {
		c := model.Content{
			Type: model.ContentTypeTvShow, Source: model.SourceTmdb, ID: id, Title: "Synthetic Orbit",
			ReleaseYear: 2015, VoteCount: model.NewNullUint(votes),
		}
		if seasons != "" {
			c.Attributes = []model.ContentAttribute{{Source: model.SourceTmdb, Key: tmdb.AttrKeyNumberOfSeasons, Value: seasons}}
		}
		return search.ContentResultItem{Content: c}
	}
	for name, tc := range map[string]struct {
		items       []search.ContentResultItem
		want, tried string
	}{
		"current":                          {[]search.ContentResultItem{show("1", "3", 900)}, "1", ""},
		"current, little-known namesake":   {[]search.ContentResultItem{show("1", "3", 900), show("2", "3", 2)}, "1", ""},
		"no season count":                  {[]search.ContentResultItem{show("1", "", 900)}, "", "1"},
		"outdated namesake":                {[]search.ContentResultItem{show("1", "3", 900), show("2", "", 0)}, "", "1"},
		"one season short":                 {[]search.ContentResultItem{show("1", "1", 900)}, "", "1"},
		"several seasons short":            {[]search.ContentResultItem{show("1", "1", 900)}, "", ""},
		"namesakes that are equally known": {[]search.ContentResultItem{show("1", "3", 900), show("2", "3", 800)}, "", ""},
		"season of another year":           {[]search.ContentResultItem{show("1", "3", 900)}, "", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			season, year := 2, model.Year(0)
			switch name {
			case "several seasons short":
				season = 5
			case "season of another year":
				year = 2024
			}
			ctx := WithSearchAbstainAmbiguousNoYear(WithSearchEpisodes(t.Context(), model.Episodes{}.AddSeason(season)), true)
			got, err := NewLocalSearch(stubContentBackend{items: tc.items}, Config{}).ContentBySearch(ctx, model.ContentTypeTvShow, "Synthetic Orbit", year)
			require.Equal(t, tc.want, got.ID)
			if tc.want != "" {
				require.NoError(t, err)
				return
			}
			var tie *AmbiguousTitleError
			require.ErrorAs(t, err, &tie)
			require.Len(t, tie.candidates, len(tc.items))
			if tc.tried == "" {
				require.Nil(t, tie.Likely)
			} else {
				require.Equal(t, tc.tried, tie.Likely.ID)
			}
		})
	}
}

// A list much shorter than the longest season says little about a missing episode,
// except for a first season.
func TestSeasonMisfitAllowsForUnfinishedLists(t *testing.T) {
	show, err := tmdb.TvShowDetailsToTvShowModel(
		tvDetailsFixture(1, "Synthetic Orbit", "1999-09-30", 200, map[int]int{1: 5, 2: 28, 3: 14, 169: 1}, 1, 30))
	require.NoError(t, err)
	for named, want := range map[[2]int]int{
		{169, 7}:  0,
		{169, 29}: seasonsMissing,
		{1, 7}:    seasonsMissing,
		{3, 15}:   seasonsMissing,
	} {
		require.Equal(t, want, seasonMisfit(show, model.Episodes{}.AddEpisode(named[0], named[1])), "%v", named)
	}
}

func TestSeasonPackBackstop_PreservesConfirmedCompactSeasonPacks(t *testing.T) {
	t.Parallel()

	const ceiling = int64(4 * testGiB)

	// 1. Multi-video-file compact HEVC season pack (10 x 280 MiB = 2.8 GiB <= 4 GiB) keeps S02.
	var packFiles []model.TorrentFile
	for i := 1; i <= 10; i++ {
		packFiles = append(packFiles, model.TorrentFile{
			Index:     uint(i - 1),
			Path:      "Signal.Harbor.S02E" + strconv.Itoa(i) + ".720p.x265.mkv",
			Extension: model.NewNullString("mkv"),
			Size:      uint(280 * 1024 * 1024),
		})
	}
	eps := runBackstopTest(t, ceiling, model.Torrent{
		Name:        "Signal.Harbor.S02.720p.WEBRip.x265-SYNTH",
		Size:        uint(2800 * 1024 * 1024),
		FilesStatus: model.FilesStatusMulti,
		Files:       packFiles,
		Hint:        model.TorrentHint{ContentType: model.ContentTypeTvShow},
	})
	assert.Equal(t, model.Episodes{2: {}}, eps, "multi-video-file season pack <= 4 GiB must keep season claim")

	// 2. Single episode + small sample.mkv (FilesStatusMulti, only 1 primary video file) is STILL demoted.
	epsWithSample := runBackstopTest(t, ceiling, model.Torrent{
		Name:        "Signal.Harbor.S02.HDTV.x264-SYNTH",
		Size:        uint(812 * 1024 * 1024),
		FilesStatus: model.FilesStatusMulti,
		Files: []model.TorrentFile{
			{Index: 0, Path: "signal.harbor.s02.hdtv.mkv", Extension: model.NewNullString("mkv"), Size: uint(800 * 1024 * 1024)},
			{Index: 1, Path: "Sample/sample-signal.harbor.mkv", Extension: model.NewNullString("mkv"), Size: uint(12 * 1024 * 1024)},
		},
		Hint: model.TorrentHint{ContentType: model.ContentTypeTvShow},
	})
	assert.Empty(t, epsWithSample, "single episode + sample.mkv <= 4 GiB must still be demoted")

	// 3. Multi-season pack (S01-S02) <= 4 GiB keeps {1:{}, 2:{}}.
	epsMultiSeason := runBackstopTest(t, ceiling, model.Torrent{
		Name:        "Signal.Harbor.S01-S02.720p.x265-SYNTH",
		Size:        uint(2700 * 1024 * 1024),
		FilesStatus: model.FilesStatusNoInfo,
		Hint:        model.TorrentHint{ContentType: model.ContentTypeTvShow},
	})
	assert.Equal(t, model.Episodes{1: {}, 2: {}}, epsMultiSeason, "multi-season pack <= 4 GiB must keep season claims")

	// 4. Non-single-file torrent explicitly titled "Season 2" / "COMPLETE" keeps {2:{}},
	//    and EnrichTypeLocally preserves the exact same behavior.
	explicitPack := model.Torrent{
		Name:        "Signal Harbor - Season 2 COMPLETE WEB-DL 720p",
		Size:        uint(3000 * 1024 * 1024),
		FilesStatus: model.FilesStatusMulti,
		Hint:        model.TorrentHint{ContentType: model.ContentTypeTvShow},
	}
	assert.Equal(t, model.Episodes{2: {}}, runBackstopTest(t, ceiling, explicitPack))

	enriched, err := EnrichTypeLocally(
		context.Background(),
		explicitPack,
		classification.Result{
			ContentAttributes: classification.ContentAttributes{
				ContentType: model.NewNullContentType(model.ContentTypeTvShow),
			},
		},
		nil,
		LocalTypeEnrichmentOptions{SingleEpisodeMaxBytes: ceiling},
	)
	require.NoError(t, err)
	assert.Equal(t, model.Episodes{2: {}}, enriched.Episodes)
}

// A stored film with a similar title, or an alternate title from another year, is
// just the fallback for the film that TMDB may know by that very title.
func TestAdmissionLocalFilmNeedsItsTitle(t *testing.T) {
	film := func(id, title string, year model.Year, aliases ...string) search.ContentResultItem {
		c := model.Content{Type: model.ContentTypeMovie, Source: model.SourceTmdb, ID: id, Title: title, ReleaseYear: year, VoteCount: model.NewNullUint(50)}
		for i, a := range aliases {
			c.Attributes = append(c.Attributes, model.ContentAttribute{Source: model.SourceTmdb, Key: model.AltTitleAttributePrefix + strconv.Itoa(i), Value: a})
		}
		return search.ContentResultItem{Content: c}
	}
	event := []search.ContentResultItem{film("1", "Lantern Night 2019", 2019, "Lantern Night"), film("2", "Lantern Night 2018", 2018)}
	for _, tc := range []struct {
		items       []search.ContentResultItem
		title       string
		year        model.Year
		want, tried string
	}{
		{[]search.ContentResultItem{film("1", "Synthetic Orbit", 2016)}, "Synthetic Orbit", 2016, "1", ""},
		{[]search.ContentResultItem{film("1", "Synthetic Orbit", 2016)}, "Synthetic Orbit", 2015, "1", ""},
		{[]search.ContentResultItem{film("1", "Synthetic Orbit", 2016)}, "Synthetic Orbits", 2016, "", "1"},
		{[]search.ContentResultItem{film("1", "The Lamplighter", 2016, "Synthetic Orbit")}, "Synthetic Orbit", 2016, "1", ""},
		{[]search.ContentResultItem{film("1", "The Lamplighter", 2016, "Synthetic Orbit")}, "Synthetic Orbit", 2015, "", "1"},
		{event, "Lantern Night", 2018, "2", ""},
		{event, "Lantern Night 2018", 2018, "2", ""},
		{event[:1], "Lantern Night", 2018, "", "1"},
		{[]search.ContentResultItem{film("1", "Lantern Night 2018", 2018), film("2", "Lantern Night", 2018)}, "Lantern Night", 2018, "2", ""},
		{[]search.ContentResultItem{film("1", "Lantern Night 0", 2018)}, "Lantern Night", 0, "", ""},
	} {
		ctx := WithSearchAbstainAmbiguousNoYear(t.Context(), true)
		got, err := NewLocalSearch(stubContentBackend{items: tc.items}, Config{AltTitleMatch: true, FuzzyMatchEnabled: true}).ContentBySearch(ctx, model.ContentTypeMovie, tc.title, tc.year)
		require.Equal(t, tc.want, got.ID, "%s %d", tc.title, tc.year)
		if tc.tried != "" {
			var tie *AmbiguousTitleError
			require.ErrorAs(t, err, &tie)
			require.Equal(t, tc.tried, tie.Likely.ID)
		}
	}
	// TMDB's own hits lose the year the same way.
	q := tmdbTitleQuery{title: "Lantern Night", year: 2018, fuzzy: true}
	ranked, scores, err := q.rank([]tmdbCandidate{{id: 1, titles: []string{"Lantern Night 2019"}, penalty: 1}, {id: 2, titles: []string{"Lantern Night 2018"}}})
	require.NoError(t, err)
	require.EqualValues(t, 2, ranked[0].id)
	require.Zero(t, scores[0].levDist)
}

// Without the tie rule of admission, votes only decide between equal years.
func TestClassicLocalSearchPutsYearBeforeVotes(t *testing.T) {
	film := func(id string, year model.Year, votes uint) search.ContentResultItem {
		return search.ContentResultItem{Content: model.Content{
			Type: model.ContentTypeMovie, Source: model.SourceTmdb, ID: id, Title: "Synthetic Orbit", ReleaseYear: year, VoteCount: model.NewNullUint(votes),
		}}
	}
	items := []search.ContentResultItem{film("1", 2015, 90_000), film("2", 2016, 3), film("3", 2016, 40)}
	got, err := NewLocalSearch(stubContentBackend{items: items}, Config{}).ContentBySearch(t.Context(), model.ContentTypeMovie, "Synthetic Orbit", 2016)
	require.NoError(t, err)
	require.Equal(t, "3", got.ID)
}
