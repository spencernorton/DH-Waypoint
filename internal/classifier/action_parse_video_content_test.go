package classifier

import (
	"context"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	classifier_mocks "github.com/spencernorton/DH-Waypoint/internal/classifier/mocks"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	tmdb_mocks "github.com/spencernorton/DH-Waypoint/internal/tmdb/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

const (
	testGiB = 1024 * 1024 * 1024
)

// newBackstopTestClassifier builds a Compiler wired with the supplied size
// ceiling and stub search/TMDB mocks that return unmatched for all queries.
func newBackstopTestClassifier(t *testing.T, ceiling int64) (Compiler, *classifier_mocks.LocalSearch, *tmdb_mocks.Client) {
	t.Helper()
	search := classifier_mocks.NewLocalSearch(t)
	tmdbClient := tmdb_mocks.NewClient(t)
	c := compiler{
		options: []compilerOption{
			compilerFeatures(defaultFeatures),
			celEnvOption,
		},
		dependencies: dependencies{
			search:                search,
			tmdbClient:            tmdbClient,
			singleEpisodeMaxBytes: ceiling,
		},
	}
	return c, search, tmdbClient
}

// runBackstopTest compiles the full core source (so parse_video_content runs
// in its usual workflow context) and returns the episode map for torrent t.
func runBackstopTest(
	t *testing.T,
	ceiling int64,
	torrent model.Torrent,
) model.Episodes {
	t.Helper()

	c, search, tmdbClient := newBackstopTestClassifier(t, ceiling)

	// Stub out all search / TMDB calls so they return "unmatched" safely.
	anyCtx := mock.MatchedBy(func(ctx any) bool {
		_, ok := ctx.(context.Context)
		return ok
	})
	search.On("ContentBySearch", anyCtx, mock.Anything, mock.Anything, mock.Anything).
		Return(model.Content{}, classification.ErrUnmatched).Maybe()
	// Use Maybe() so tests that don't reach TMDB don't fail on unexpected-call
	// assertions; return empty structs so the mock type-assertion doesn't panic.
	tmdbClient.On("SearchTv", anyCtx, mock.Anything).
		Return(tmdb.SearchTvResponse{}, nil).Maybe()
	tmdbClient.On("SearchMovie", anyCtx, mock.Anything).
		Return(tmdb.SearchMovieResponse{}, nil).Maybe()
	tmdbClient.On("TvDetails", anyCtx, mock.Anything).
		Return(tmdb.TvDetailsResponse{}, nil).Maybe()
	tmdbClient.On("MovieDetails", anyCtx, mock.Anything).
		Return(tmdb.MovieDetailsResponse{}, nil).Maybe()
	tmdbClient.On("FindByID", anyCtx, mock.Anything).
		Return(tmdb.FindByIDResponse{}, nil).Maybe()

	source, err := yamlSourceProvider{rawSourceProvider: coreSourceProvider{}}.source()
	if err != nil {
		t.Fatal("failed to load core source:", err)
	}

	runner, err := c.Compile(source)
	if err != nil {
		t.Fatal("failed to compile:", err)
	}

	result, err := runner.Run(context.Background(), "default", Flags{}, torrent)
	if err != nil {
		t.Logf("run error (may be expected): %v", err)
	}

	return result.Episodes
}

// TestSeasonPackSizeBackstop verifies the season-pack size backstop behaviour
// inside the parse_video_content action running in the full core workflow.
func TestSeasonPackSizeBackstop(t *testing.T) {
	t.Parallel()

	const ceiling = int64(4 * testGiB)

	cases := []struct {
		name         string
		torrentName  string
		size         uint
		ceiling      int64
		wantNilEps   bool // true → expect nil/empty after backstop
		wantEpisodes model.Episodes
	}{
		{
			// Small torrent → season-only is demoted (episodes cleared).
			name:        "small season-only is demoted",
			torrentName: "ShowName.S02.HDTV.mkv",
			size:        uint(300 * 1024 * 1024), // 300 MiB
			ceiling:     ceiling,
			wantNilEps:  true,
		},
		{
			// Large genuine pack → backstop does NOT fire.
			name:         "large season pack is kept",
			torrentName:  "ShowName.S02.720p.BluRay.mkv",
			size:         uint(25 * testGiB), // 25 GiB
			ceiling:      ceiling,
			wantEpisodes: model.Episodes{2: {}},
		},
		{
			// Exactly at the ceiling → backstop fires (≤ ceiling).
			name:        "at ceiling is demoted",
			torrentName: "ShowName.S03.1080p.mkv",
			size:        uint(ceiling),
			ceiling:     ceiling,
			wantNilEps:  true,
		},
		{
			// One byte above ceiling → backstop does NOT fire.
			name:         "one byte above ceiling is kept",
			torrentName:  "ShowName.S03.1080p.mkv",
			size:         uint(ceiling) + 1,
			ceiling:      ceiling,
			wantEpisodes: model.Episodes{3: {}},
		},
		{
			// Specific episode present → backstop must not touch it.
			name:         "episode-specific parse is untouched",
			torrentName:  "ShowName.S02E05.1080p.mkv",
			size:         uint(500 * 1024 * 1024), // 500 MiB
			ceiling:      ceiling,
			wantEpisodes: model.Episodes{2: {5: {}}},
		},
		{
			// Backstop disabled (ceiling == 0) → season-only kept as-is.
			name:         "backstop disabled keeps season-only",
			torrentName:  "ShowName.S02.720p.mkv",
			size:         uint(300 * 1024 * 1024),
			ceiling:      0,
			wantEpisodes: model.Episodes{2: {}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Pre-set ContentType via hint so the core workflow's
			// parse_video_content condition ("result.contentType in
			// [movie, tv_show]") is satisfied regardless of file-size
			// heuristics (which require real Files entries to work).
			eps := runBackstopTest(t, tc.ceiling, model.Torrent{
				Name:        tc.torrentName,
				Size:        tc.size,
				FilesStatus: model.FilesStatusSingle,
				Hint: model.TorrentHint{
					ContentType: model.ContentTypeTvShow,
				},
			})
			if tc.wantNilEps {
				assert.True(t, len(eps) == 0, "expected empty/nil episodes, got %v", eps)
			} else {
				assert.Equal(t, tc.wantEpisodes, eps)
			}
		})
	}
}

// TestIsSeasonOnlyPack validates the helper directly for edge cases.
func TestIsSeasonOnlyPack(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		episodes model.Episodes
		want     bool
	}{
		{"nil episodes", nil, false},
		{"empty episodes", model.Episodes{}, false},
		{"season only single", model.Episodes{1: {}}, true},
		{"season only multi", model.Episodes{1: {}, 2: {}}, true},
		{"has episode numbers", model.Episodes{1: {5: {}}}, false},
		{"mixed: one season-only one with episodes", model.Episodes{1: {}, 2: {5: {}}}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, isSeasonOnlyPack(tc.episodes))
		})
	}
}

func runBackstopResultTest(
	t *testing.T,
	ceiling int64,
	torrent model.Torrent,
) classification.Result {
	t.Helper()

	c, search, tmdbClient := newBackstopTestClassifier(t, ceiling)
	anyCtx := mock.MatchedBy(func(ctx any) bool {
		_, ok := ctx.(context.Context)
		return ok
	})
	search.On("ContentBySearch", anyCtx, mock.Anything, mock.Anything, mock.Anything).
		Return(model.Content{}, classification.ErrUnmatched).Maybe()
	tmdbClient.On("SearchTv", anyCtx, mock.Anything).
		Return(tmdb.SearchTvResponse{}, nil).Maybe()
	tmdbClient.On("SearchMovie", anyCtx, mock.Anything).
		Return(tmdb.SearchMovieResponse{}, nil).Maybe()
	tmdbClient.On("TvDetails", anyCtx, mock.Anything).
		Return(tmdb.TvDetailsResponse{}, nil).Maybe()
	tmdbClient.On("MovieDetails", anyCtx, mock.Anything).
		Return(tmdb.MovieDetailsResponse{}, nil).Maybe()
	tmdbClient.On("FindByID", anyCtx, mock.Anything).
		Return(tmdb.FindByIDResponse{}, nil).Maybe()

	source, err := yamlSourceProvider{rawSourceProvider: coreSourceProvider{}}.source()
	if err != nil {
		t.Fatal("failed to load core source:", err)
	}
	runner, err := c.Compile(source)
	if err != nil {
		t.Fatal("failed to compile:", err)
	}
	result, err := runner.Run(context.Background(), "default", Flags{}, torrent)
	if err != nil {
		t.Logf("run error (may be expected): %v", err)
	}
	return result
}

func TestSmallBareSeasonSingleFileWithYearRevertsToMovie(t *testing.T) {
	t.Parallel()

	const ceiling = int64(4 * testGiB)
	singleFile := func(name string, sz uint) model.Torrent {
		return model.Torrent{
			Name:        name,
			Size:        sz,
			FilesStatus: model.FilesStatusSingle,
			Extension:   model.NewNullString("mkv"),
		}
	}

	// 1. Get Out encoder metadata with S91 classifies directly as movie.
	getOut := runBackstopResultTest(t, ceiling, singleFile(
		"Get Out 2017  (1080p x265 10bit S91 Joy).mkv",
		uint(1500*1024*1024),
	))
	assert.True(t, getOut.ContentType.Valid)
	assert.Equal(t, model.ContentTypeMovie, getOut.ContentType.ContentType)
	assert.Equal(t, "Get Out", getOut.BaseTitle.String)
	assert.Equal(t, model.Year(2017), getOut.Date.Year)
	assert.Empty(t, getOut.Episodes)

	// 2. Small single-file bare-season match with a year demotes back to movie.
	demotedMovie := runBackstopResultTest(t, ceiling, singleFile(
		"Some.Movie.2019.S08.Rip.mkv",
		uint(1500*1024*1024),
	))
	assert.True(t, demotedMovie.ContentType.Valid)
	assert.Equal(t, model.ContentTypeMovie, demotedMovie.ContentType.ContentType)
	assert.Equal(t, model.Year(2019), demotedMovie.Date.Year)
	assert.Empty(t, demotedMovie.Episodes)

	// 3. Explicit "Season N" wording stays tv_show even when single-file and small.
	explicitSeason := runBackstopResultTest(t, ceiling, singleFile(
		"Mini.Series.2020.Season.1.mkv",
		uint(1500*1024*1024),
	))
	assert.True(t, explicitSeason.ContentType.Valid)
	assert.Equal(t, model.ContentTypeTvShow, explicitSeason.ContentType.ContentType)

	// 4. Real TV shows without movie shape remain tv_show.
	simpsons := runBackstopResultTest(t, ceiling, singleFile(
		"The Simpsons S35.mkv",
		uint(25*testGiB),
	))
	assert.True(t, simpsons.ContentType.Valid)
	assert.Equal(t, model.ContentTypeTvShow, simpsons.ContentType.ContentType)
	assert.Equal(t, model.Episodes{35: {}}, simpsons.Episodes)

	buildingGiants := runBackstopResultTest(t, ceiling, singleFile(
		"Building Giants S05E09.mkv",
		uint(900*1024*1024),
	))
	assert.True(t, buildingGiants.ContentType.Valid)
	assert.Equal(t, model.ContentTypeTvShow, buildingGiants.ContentType.ContentType)
	assert.Equal(t, model.Episodes{5: {9: {}}}, buildingGiants.Episodes)

	// 5. Explicit Season/Part/Ep wording MUST stay tv_show even on small single-file releases with a year.
	for _, tvName := range []string{
		"Fargo.2014.Season.5.Part.2.1080p.mkv",
		"The.Crown.2016.S03.Part.4.1080p.WEB-DL.mkv",
		"The.Bear.2022.S02.1080p.Ep04.mkv",
	} {
		res := runBackstopResultTest(t, ceiling, singleFile(tvName, uint(1200*1024*1024)))
		assert.True(t, res.ContentType.Valid, "%s should have valid ContentType", tvName)
		assert.Equal(t, model.ContentTypeTvShow, res.ContentType.ContentType, "%s must stay tv_show", tvName)
	}

	// 6. Parenthesized TV season with trailing tech specs MUST stay tv_show.
	for _, tvParen := range []string{
		"Show Name (S01 1080p x265).mkv",
		"Anime (S02 BD 1080p).mkv",
	} {
		res := runBackstopResultTest(t, ceiling, singleFile(tvParen, uint(1200*1024*1024)))
		assert.True(t, res.ContentType.Valid, "%s should have valid ContentType", tvParen)
		assert.Equal(t, model.ContentTypeTvShow, res.ContentType.ContentType, "%s must stay tv_show", tvParen)
	}

	doctorWho := runBackstopResultTest(t, ceiling, singleFile(
		"Doctor Who S01.mkv",
		uint(12*testGiB),
	))
	assert.True(t, doctorWho.ContentType.Valid)
	assert.Equal(t, model.ContentTypeTvShow, doctorWho.ContentType.ContentType)
	assert.Equal(t, model.Episodes{1: {}}, doctorWho.Episodes)
}

// A stored match is attached before the name is read; the languages must come
// out the same as when the match is found after reading the name.
func TestStoredMatchKeepsLanguagesFromName(t *testing.T) {
	t.Parallel()

	content := model.Content{
		Type: model.ContentTypeTvShow, Source: "tmdb", ID: "1", Title: "Example Show",
		OriginalLanguage: model.NullLanguage{Language: "ja", Valid: true},
	}
	for name, want := range map[string][]model.Language{
		"[Group] Example Show S2 - 07 [English Dub] [WEB-DL 720p].mkv": {"en"},
		"[Group] Example Show S2 - 07 [WEB-DL 720p].mkv":               {"ja"},
	} {
		c, search, _ := newBackstopTestClassifier(t, 0)
		search.On("ContentByID", mock.Anything, mock.Anything).Return(content, nil)
		source, err := yamlSourceProvider{rawSourceProvider: coreSourceProvider{}}.source()
		if err != nil {
			t.Fatal(err)
		}
		runner, err := c.Compile(source)
		if err != nil {
			t.Fatal(err)
		}
		result, err := runner.Run(context.Background(), "default", nil, model.Torrent{
			Name: name, Size: testGiB, FilesStatus: model.FilesStatusSingle,
			Extension: model.NewNullString("mkv"),
			Hint: model.TorrentHint{
				ContentType: model.ContentTypeTvShow, ContentSource: model.NewNullString("tmdb"), ContentID: model.NewNullString("1"),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		assert.ElementsMatch(t, want, result.Languages.Slice(), name)
		assert.Equal(t, "1", result.Content.ID)
	}
}
