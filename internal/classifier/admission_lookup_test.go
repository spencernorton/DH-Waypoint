package classifier

import (
	"context"
	"errors"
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
		r.Results = append(r.Results, tmdb.SearchTvResult{ID: int64(i + 1), Name: "Synthetic Orbit", Popularity: float32(100 - i)})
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
		{"impossible sole hit", []int{1}, nil, classification.ErrUnmatched, "", []int64{1}},
		{"impossible top three", []int{1, 2, 1, 3}, nil, classification.ErrUnmatched, "", []int64{1, 2, 3}},
		{"popular namesake also feasible", []int{8, 6}, nil, classification.ErrUnmatched, "", []int64{1, 2}},
		{"episode resolves tie", []int{1, 9}, nil, nil, "2", []int64{1, 2}},
		{"details unavailable", []int{8, 9}, unavailable, unavailable, "", []int64{1}},
		{"removed candidate", []int{8, 9}, tmdb.ErrNotFound, nil, "2", []int64{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &admissionCatalog{seasons: tc.seasons, fail: tc.fail}
			got, err := LookupTMDBBySearch(t.Context(), client, model.ContentTypeTvShow, "Synthetic Orbit", 0, model.Episodes{}.AddEpisode(6, 1), false, true)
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
		ranked, _ := rankMatchCandidatesScored("Synthetic Orbit", candidates, func(t []string) []string { return t }, nil, nil, true)
		if len(ranked) != 1 {
			b.Fatal("missing title")
		}
	}
}

type admissionMovieCatalog struct {
	tmdb.Client
	details    int
	detailDate string
}

func (m *admissionMovieCatalog) SearchMovie(context.Context, tmdb.SearchMovieRequest) (tmdb.SearchMovieResponse, error) {
	return tmdb.SearchMovieResponse{Results: []tmdb.SearchMovieResult{{ID: 77, Title: "Synthetic Orbit", ReleaseDate: "2002-01-01"}}}, nil
}
func (m *admissionMovieCatalog) MovieDetails(context.Context, tmdb.MovieDetailsRequest) (tmdb.MovieDetailsResponse, error) {
	m.details++
	return tmdb.MovieDetailsResponse{ID: 77, Title: "Synthetic Orbit", ReleaseDate: m.detailDate}, nil
}
func TestAdmissionMovieRejectsDistantYearBeforeFetchingDetails(t *testing.T) {
	m := &admissionMovieCatalog{detailDate: "2002-01-01"}
	_, err := LookupTMDBBySearch(t.Context(), m, model.ContentTypeMovie, "Synthetic Orbit", 2023, nil, false, true)
	require.ErrorIs(t, err, classification.ErrUnmatched)
	require.Zero(t, m.details)
	c, err := LookupTMDBBySearch(t.Context(), m, model.ContentTypeMovie, "Synthetic Orbit", 2003, nil, false, true)
	require.NoError(t, err)
	require.Equal(t, "77", c.ID)
	require.Equal(t, 1, m.details)
	// Details can disagree with a stale summary of a namesake.
	m.detailDate = "2025-07-12"
	_, err = LookupTMDBBySearch(t.Context(), m, model.ContentTypeMovie, "Synthetic Orbit", 2002, nil, false, true)
	require.ErrorIs(t, err, classification.ErrUnmatched)
}

func TestAmbiguousTopConfidenceDisambiguation(t *testing.T) {
	dominant := []scoredMatchCandidate{
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 2400, popularity: 80},
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 2, popularity: 0.6},
	}
	require.False(t, ambiguousTop(dominant), "dominant established title must beat obscure 2-vote namesake")

	genuineTie := []scoredMatchCandidate{
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 450, popularity: 40},
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 180, popularity: 25},
	}
	require.True(t, ambiguousTop(genuineTie), "two established namesakes must still abstain without year")

	maskedThirdRival := []scoredMatchCandidate{
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 2400, popularity: 80},
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 2, popularity: 50},
		{levDist: 0, penalty: 0, preferLang: true, voteCount: 450, popularity: 20},
	}
	require.True(t, ambiguousTop(maskedThirdRival), "an established 3rd rival masked by a high-popularity low-vote 2nd candidate must still abstain")
}
