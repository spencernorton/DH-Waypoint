package classifier

import (
	"context"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	"github.com/stretchr/testify/require"
)

const broadcastTitle = "Kestrelglass Dispatch"

// Keep the search summaries independent of the details and of the stored rows.
type broadcastCatalog struct {
	namesakeCounter
	hits []tmdb.SearchTvResult
}

func broadcastTMDB(shows ...tmdb.TvDetailsResponse) *broadcastCatalog {
	c := &broadcastCatalog{}
	c.shows = shows
	for _, d := range shows {
		c.hits = append(c.hits, tmdb.SearchTvResult{
			ID: d.ID, Name: d.Name, OriginalName: d.OriginalName, FirstAirDate: d.FirstAirDate, VoteCount: d.VoteCount,
		})
	}
	return c
}

func (c *broadcastCatalog) SearchTv(context.Context, tmdb.SearchTvRequest) (tmdb.SearchTvResponse, error) {
	c.searches++
	return tmdb.SearchTvResponse{Results: c.hits}, nil
}

func broadcastShow(id int64, first, last string, seasons int, votes int64) tmdb.TvDetailsResponse {
	d := tvDetailsFixture(id, broadcastTitle, first, seasons, map[int]int{seasons: 20}, 1, votes)
	d.LastAirDate, d.ExternalIDs.TVDBID = last, id+700000
	return d
}

func broadcastLocal(t *testing.T, shows ...tmdb.TvDetailsResponse) LocalSearch {
	t.Helper()
	var rows namesakeRows
	for _, d := range shows {
		row, err := tmdb.TvShowDetailsToTvShowModel(d)
		require.NoError(t, err)
		rows.rows = append(rows.rows, row)
	}
	return NewAdmissionSearch(rows, Config{FuzzyMatchEnabled: true})
}

func TestBroadcastRivalLocal(t *testing.T) {
	active := broadcastShow(91001, "2019-01-03", "2025-01-03", 7, 300)
	future := broadcastShow(91002, "2027-01-03", "", 1, 5000)
	ended := broadcastShow(91003, "2009-01-03", "2014-01-03", 6, 250)
	for _, tc := range []struct {
		name         string
		rivals       []tmdb.TvDetailsResponse
		wantSearches int
	}{
		{"absent from local catalogue", nil, 0},
		{"after air year", []tmdb.TvDetailsResponse{future}, 0},
		{"end date needs checking", []tmdb.TvDetailsResponse{ended}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := broadcastLocal(t, append(tc.rivals, active)...)
			counter := broadcastTMDB(future, ended, active)
			client := RememberTMDB(counter)
			for _, yearSeason := range []bool{false, true} {
				ctx := WithSearchAbstainAmbiguousNoYear(t.Context(), true)
				year, episodes := model.Year(2024), model.Episodes(nil)
				if yearSeason {
					year, episodes = 0, model.Episodes{}.AddEpisode(2024, 1)
					ctx = WithSearchEpisodes(ctx, episodes)
				} else {
					ctx = WithSearchAirDated(ctx, true)
				}
				got, err := local.ContentBySearch(ctx, model.ContentTypeTvShow, broadcastTitle, year)
				if err != nil {
					var tie *AmbiguousTitleError
					require.ErrorAs(t, err, &tie)
					got, err = LookupTMDBBySearch(ctx, client, model.ContentTypeTvShow, broadcastTitle, year, episodes, false, true, tie)
				}
				require.NoError(t, err)
				require.Equal(t, "91001", got.ID)
				require.Equal(t, tc.wantSearches, counter.searches)
			}
			if tc.wantSearches == 0 {
				require.Empty(t, counter.details)
			} else {
				require.Equal(t, map[int64]int{91001: 1, 91003: 1}, counter.details)
			}
		})
	}
}

func TestBroadcastRivalDaily(t *testing.T) {
	spring := broadcastShow(92001, "2020-02-01", "2024-05-20", 5, 900)
	autumn := broadcastShow(92002, "2024-09-01", "2025-05-30", 2, 4)
	stale := autumn
	stale.FirstAirDate = "2024-11-01"
	local := broadcastLocal(t, spring, stale)
	counter := broadcastTMDB(spring, autumn)
	client := RememberTMDB(counter)
	for _, tc := range []struct{ day, want string }{
		{"2024-03-15", "92001"}, // the rival has not premiered
		{"2024-07-15", ""},      // neither ran
		{"2024-09-15", "92002"}, // details correct the stored premiere
		{"2024-09-16", "92002"},
	} {
		ctx := WithSearchAirDate(WithSearchAirDated(WithSearchAbstainAmbiguousNoYear(t.Context(), true), true), parseDate(tc.day))
		_, err := local.ContentBySearch(ctx, model.ContentTypeTvShow, broadcastTitle, 2024)
		var tie *AmbiguousTitleError
		require.ErrorAs(t, err, &tie)
		require.NotNil(t, tie.Likely)
		require.Equal(t, "92001", tie.Likely.ID)
		got, err := LookupTMDBBySearch(ctx, client, model.ContentTypeTvShow, broadcastTitle, 2024, nil, false, true, tie)
		if tc.want == "" {
			require.ErrorIs(t, err, classification.ErrUnmatched)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, tc.want, got.ID, tc.day)
		if tc.day == "2024-03-15" {
			require.Equal(t, map[int64]int{92001: 1}, counter.details)
		}
	}
	require.Equal(t, 1, counter.searches)
	require.Equal(t, map[int64]int{92001: 1, 92002: 1}, counter.details)
}

func TestBroadcastRivalRegional(t *testing.T) {
	us := broadcastShow(93001, "2017-02-01", "2025-04-01", 9, 60)
	gb := broadcastShow(93002, "2019-02-01", "2025-04-01", 7, 60)
	au := broadcastShow(93003, "2023-02-01", "2024-04-01", 2, 60)
	local := broadcastLocal(t, us, gb, au)
	for _, tc := range []struct {
		name, country string
		season        int
		want          string
	}{
		{"all three fit", "", 2, ""},
		{"two still fit", "", 6, ""},
		{"only one fits", "", 9, "93001"},
		{"marked third edition", "AU", 2, "93003"},
		{"marked second edition", "GB", 6, "93002"},
		{"marked edition lacks the season", "AU", 6, ""},
		{"no edition in this country", "NZ", 2, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := broadcastTMDB(us, gb, au)
			for i, country := range []string{"US", "GB", "AU"} {
				counter.hits[i].OriginCountry = []string{country}
			}
			episodes := model.Episodes{}.AddEpisode(tc.season, 1)
			ctx := WithSearchEpisodes(WithSearchAbstainAmbiguousNoYear(t.Context(), true), episodes)
			got, err := local.ContentBySearch(ctx, model.ContentTypeTvShow, broadcastTitle, 0)
			if tc.season == 9 {
				require.NoError(t, err)
				require.Equal(t, tc.want, got.ID)
				return
			}
			var tie *AmbiguousTitleError
			require.ErrorAs(t, err, &tie)
			if tc.country != "" {
				ctx = WithSearchCountryOnly(ctx, tc.country)
			}
			got, err = LookupTMDBBySearch(ctx, counter, model.ContentTypeTvShow, broadcastTitle, 0, episodes, false, true, tie)
			if tc.want == "" {
				require.ErrorIs(t, err, classification.ErrUnmatched)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got.ID)
			switch tc.country {
			case "AU":
				require.Equal(t, map[int64]int{93003: 1}, counter.details)
			case "GB":
				require.Equal(t, map[int64]int{93002: 1}, counter.details)
			case "NZ":
				require.Empty(t, counter.details)
			}
		})
	}
}

func TestBroadcastRivalRequiresEvidence(t *testing.T) {
	strong := broadcastShow(94001, "2020-01-01", "2023-12-10", 4, 900)
	rival := broadcastShow(94002, "2022-01-01", "", 3, 4)
	ctx := WithSearchAirDated(WithSearchAbstainAmbiguousNoYear(t.Context(), true), true)
	_, err := broadcastLocal(t, strong, rival).ContentBySearch(ctx, model.ContentTypeTvShow, broadcastTitle, 2024)
	var tie *AmbiguousTitleError
	require.ErrorAs(t, err, &tie)
	require.NotNil(t, tie.Likely)
	require.Equal(t, "94001", tie.Likely.ID)
	t.Run("country needs a matching search hit even for the likely answer", func(t *testing.T) {
		client := broadcastTMDB(strong, rival)
		client.hits[0].OriginCountry = []string{"US"}
		_, err := LookupTMDBBySearch(WithSearchCountryOnly(ctx, "NZ"), client, model.ContentTypeTvShow, broadcastTitle, 2024, nil, false, true, tie)
		require.ErrorIs(t, err, classification.ErrUnmatched)
		require.Empty(t, client.details)
	})
	t.Run("both editions confirmed in the same country", func(t *testing.T) {
		client := broadcastTMDB(strong, rival)
		for i := range client.hits {
			client.hits[i].OriginCountry = []string{"US"}
		}
		got, err := LookupTMDBBySearch(WithSearchCountryOnly(ctx, "US"), client, model.ContentTypeTvShow, broadcastTitle, 2024, nil, false, true, tie)
		require.NoError(t, err)
		require.Equal(t, "94001", got.ID)
	})
	t.Run("another show's air dates cannot prove the popular rival aired", func(t *testing.T) {
		popular := rival
		popular.VoteCount = 3000
		third := broadcastShow(94003, "2021-06-01", "2025-05-01", 4, 3)
		client := broadcastTMDB(strong, popular, third)
		got, err := LookupTMDBBySearch(ctx, client, model.ContentTypeTvShow, broadcastTitle, 2024, nil, false, true, tie)
		require.NoError(t, err)
		require.Equal(t, "94001", got.ID)
	})
	for _, tc := range []struct{ name, first, last, want string }{
		{"rival missing from TMDB", "", "", "94001"},
		{"unknown end is not proof", "2022-01-01", "", "94001"},
		{"search predates real premiere", "2027-02-01", "", "94001"},
		{"positive evidence", "2022-01-01", "2025-01-10", "94002"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := broadcastTMDB(strong, rival)
			if tc.first == "" {
				counter.shows, counter.hits = counter.shows[:1], counter.hits[:1]
			} else {
				counter.shows[1].FirstAirDate, counter.shows[1].LastAirDate = tc.first, tc.last
			}
			got, err := LookupTMDBBySearch(ctx, counter, model.ContentTypeTvShow, broadcastTitle, 2024, nil, false, true, tie)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.ID)
			require.Equal(t, 1, counter.searches)
			require.Equal(t, map[int64]int{94001: 1, 94002: 1}, counter.details)
		})
	}
}

func TestBroadcastRivalSeasonDate(t *testing.T) {
	early := broadcastShow(95001, "2018-01-01", "2024-11-01", 3, 45)
	late := broadcastShow(95002, "2022-01-01", "2025-11-01", 3, 45)
	early.Seasons[0].AirDate = "2024-03-02"
	late.Seasons[0].AirDate = "2024-10-02"
	episodes := model.Episodes{}.AddEpisode(3, 1)
	t.Run("a future season does not prove an ended rival aired", func(t *testing.T) {
		strong, ended := late, early
		strong.VoteCount, ended.VoteCount, ended.LastAirDate = 900, 3, "2024-04-02"
		ctx := WithSearchEpisodes(WithSearchAbstainAmbiguousNoYear(t.Context(), true), episodes)
		ctx = WithSearchAirDate(WithSearchAirDated(ctx, true), parseDate("2024-06-01"))
		_, err := broadcastLocal(t, strong, ended).ContentBySearch(ctx, model.ContentTypeTvShow, broadcastTitle, 2024)
		var tie *AmbiguousTitleError
		require.ErrorAs(t, err, &tie)
		require.NotNil(t, tie.Likely)
		got, err := LookupTMDBBySearch(ctx, broadcastTMDB(strong, ended), model.ContentTypeTvShow, broadcastTitle, 2024, episodes, false, true, tie)
		require.ErrorIs(t, err, classification.ErrUnmatched)
		require.Empty(t, got.ID)
	})
	for _, tc := range []struct{ day, want string }{
		{"2024-03-02", "95001"},
		{"2024-03-01", "95001"}, // allow one day for time zones
		{"2024-01-01", ""},
	} {
		t.Run(tc.day, func(t *testing.T) {
			ctx := WithSearchAirDate(WithSearchAirDated(t.Context(), true), parseDate(tc.day))
			got, err := LookupTMDBBySearch(ctx, broadcastTMDB(late, early), model.ContentTypeTvShow, broadcastTitle, 2024, episodes, false, true, nil)
			if tc.want == "" {
				require.ErrorIs(t, err, classification.ErrUnmatched)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got.ID)
		})
	}
}

func TestBroadcastRivalYearMeaning(t *testing.T) {
	older := broadcastShow(95003, "2018-01-01", "2025-11-01", 3, 45)
	newer := broadcastShow(95004, "2024-01-01", "2026-11-01", 3, 45)
	older.Seasons[0].AirDate = "2024-03-02"
	newer.Seasons[0].AirDate = "2026-10-02"
	episodes := model.Episodes{}.AddEpisode(3, 1)
	for _, tc := range []struct {
		name  string
		dated bool
		want  string
	}{
		{"series premiere year", false, "95004"},
		{"episode air year", true, "95003"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithSearchAirDated(t.Context(), tc.dated)
			got, err := LookupTMDBBySearch(ctx, broadcastTMDB(newer, older), model.ContentTypeTvShow, broadcastTitle, 2024, episodes, false, true, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.ID)
		})
	}
}

func TestBroadcastRivalFilmYear(t *testing.T) {
	const title = "Hearthvale Gyroscope"
	client := namesakeClient{films: []namesakeFilm{
		{id: 96001, title: title, searched: "2024-07-01", released: "1988-07-01", votes: 800},
		{id: 96002, title: title, searched: "2024-03-01", released: "2024-03-01", votes: 3},
	}}
	got, err := LookupTMDBBySearch(t.Context(), client, model.ContentTypeMovie, title, 2024, nil, false, true, nil)
	require.NoError(t, err)
	require.Equal(t, "96002", got.ID)
}

func TestBroadcastRivalFutureSeasonYearOnlyDoesNotPickEndedNamesake(t *testing.T) {
	future := broadcastShow(97001, "2020-01-01", "2026-11-01", 3, 45)
	future.Seasons[0].AirDate = "2026-10-01"
	ended := broadcastShow(97002, "2010-01-01", "2014-05-01", 3, 45)
	ended.Seasons[0].AirDate = "2014-01-01"
	episodes := model.Episodes{}.AddEpisode(3, 1)
	ctx := WithSearchAirDated(t.Context(), true)
	_, err := LookupTMDBBySearch(ctx, broadcastTMDB(future, ended), model.ContentTypeTvShow, broadcastTitle, 2024, episodes, false, true, nil)
	require.ErrorIs(t, err, classification.ErrUnmatched)
}
