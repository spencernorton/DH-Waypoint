package admission

import (
	"strings"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/database/fts"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestBackfillContentAttributeKeys(t *testing.T) {
	c := model.Content{
		Type:   model.ContentTypeMovie,
		Source: "tmdb",
		ID:     "12345",
		Attributes: []model.ContentAttribute{
			{Source: "imdb", Key: "id", Value: "tt13414318"},
			{Source: "tmdb", Key: "poster_path", Value: "/poster.jpg"},
		},
	}
	attrs := normalizeContentAttributes(c)
	require.Len(t, attrs, 2)
	for _, a := range attrs {
		require.Equal(t, model.ContentTypeMovie, a.ContentType)
		require.Equal(t, "tmdb", a.ContentSource)
		require.Equal(t, "12345", a.ContentID)
	}
	// Original slice must not be mutated in place.
	require.Empty(t, c.Attributes[0].ContentSource)
	require.Empty(t, c.Attributes[0].ContentID)
}

func TestMappedReleaseDate(t *testing.T) {
	t.Parallel()
	mapped := MappedResult{Content: model.Content{Type: model.ContentTypeTvShow, ReleaseYear: 2019}}
	mapped.Attributes.Date = model.Date{Year: 2026}
	full := model.NewDateFromParts(2026, 12, 10)
	for _, tc := range []struct {
		name string
		want model.Date
	}{
		{"Synthetic.Nightly.2026.12.10.1080p", full},
		{"2026-12-10 Nightly", full},
		{"Synthetic_Nightly_2026_12_10", full},
		{"Nightly 2026 12 10 WEB", full},
		{"Nightly.2024.02.29", model.NewDateFromParts(2024, 2, 29)},
		{"Nightly.2026.02.29", model.Date{}},
		{"Nightly.1900.02.29", model.Date{}},
		{"Nightly.2026.13.01", model.Date{}},
		{"Nightly.2026-12.10", model.Date{}},
		{"Nightly.2026_12 10", model.Date{}},
		{"Nightly.2026.12.10.2026.12.11", model.Date{}},
		{"Nightly.10.12.2026", model.Date{}},
		{"Nightly.2026.12.101", model.Date{}},
		{"Nightly.S2026E10", model.Date{}},
		{"Nightly.2026", model.Date{}},
		{"Nightly", model.Date{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mappedReleaseDate(&mapped, tc.name)
			require.Equal(t, tc.want, got)
			if tc.want.IsNil() {
				value, err := got.Value()
				require.NoError(t, err)
				require.Nil(t, value)
			}
		})
	}
	mapped.Attributes.Episodes = model.Episodes{2: {3: {}}}
	require.True(t, mappedReleaseDate(&mapped, "Nightly.S02E03.2026.12.10").IsNil())
	mapped.Attributes.Episodes = model.Episodes{2: {}}
	require.True(t, mappedReleaseDate(&mapped, "Nightly.S02.2026.12.10").IsNil())
	mapped.Attributes.Date = full
	require.Equal(t, full, mappedReleaseDate(&mapped, "Nightly.2026.12.11"))
	mapped.Content.Type = model.ContentTypeMovie
	mapped.Attributes.Episodes = nil
	mapped.Attributes.Date = model.Date{Year: 2019}
	gotMovieYearOnly := mappedReleaseDate(&mapped, "Nightly.2026.12.10")
	require.True(t, gotMovieYearOnly.IsNil(), "year-only movie date must not fabricate a November 30 timestamp")
	val, err := gotMovieYearOnly.Value()
	require.NoError(t, err)
	require.Nil(t, val)
	movieFull := model.NewDateFromParts(2019, 5, 1)
	mapped.Attributes.Date = movieFull
	require.Equal(t, movieFull, mappedReleaseDate(&mapped, "Nightly.2026.12.10"))
}

func TestBuildTorrentContentTsvPreservation(t *testing.T) {
	t.Parallel()
	hash, err := protocol.ParseInfoHash(strings.Repeat("b", 40))
	require.NoError(t, err)
	tor := model.Torrent{InfoHash: hash, Name: "Lantern.Bay.2021.1080p.WEB-DL.mkv", Size: 1000}

	// 1. Existing catalog row (CreatedAt non-zero) with empty Tsv must not rebuild content.Tsv.
	stored := model.Content{
		Type:        model.ContentTypeMovie,
		Source:      "tmdb",
		ID:          "10",
		Title:       "UnindexedStoredTitle",
		ReleaseYear: 2021,
		CreatedAt:   time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	tcStored := buildTorrentContent(torrentContentInput{
		InfoHash:    hash,
		Torrent:     tor,
		ContentType: model.ContentTypeMovie,
		Content:     &stored,
		PublishedAt: time.Now().UTC(),
	})
	require.NotContains(t, tcStored.Tsv.String(), "unindexedstoredtitle")

	// 2. Newly fetched row (CreatedAt zero) whose Tsv was already built (e.g. by CommitMapped)
	// must keep that vector rather than rebuilding it.
	prebuilt := model.Content{
		Type:        model.ContentTypeMovie,
		Source:      "tmdb",
		ID:          "11",
		Title:       "FreshTitleIgnoredBecausePrebuilt",
		ReleaseYear: 2021,
		Tsv:         fts.Tsvector{},
	}
	prebuilt.Tsv.AddText("sentinelvector", fts.TsvectorWeightA)
	tcPrebuilt := buildTorrentContent(torrentContentInput{
		InfoHash:    hash,
		Torrent:     tor,
		ContentType: model.ContentTypeMovie,
		Content:     &prebuilt,
		PublishedAt: time.Now().UTC(),
	})
	require.Contains(t, tcPrebuilt.Tsv.String(), "sentinelvector")
	require.NotContains(t, tcPrebuilt.Tsv.String(), "freshtitleignoredbecauseprebuilt")

	// 3. Newly fetched row (CreatedAt zero) with empty Tsv builds content.Tsv.
	fresh := model.Content{
		Type:        model.ContentTypeMovie,
		Source:      "tmdb",
		ID:          "12",
		Title:       "FreshFetchedTitle",
		ReleaseYear: 2021,
	}
	tcFresh := buildTorrentContent(torrentContentInput{
		InfoHash:    hash,
		Torrent:     tor,
		ContentType: model.ContentTypeMovie,
		Content:     &fresh,
		PublishedAt: time.Now().UTC(),
	})
	require.Contains(t, tcFresh.Tsv.String(), "freshfetchedtitle")
}

func TestDeriveIsAnimeEnglishOriginal(t *testing.T) {
	t.Parallel()
	traceTrue := []byte(`{"anime":true}`)
	traceFalse := []byte(`{"anime":false}`)
	en := model.ParseLanguage("en")
	ja := model.ParseLanguage("ja")
	none := model.NullLanguage{}

	for _, tc := range []struct {
		label string
		name  string
		trace []byte
		lang  model.NullLanguage
		want  bool
	}{
		{"en_model_true_non_fansub", "Harbor.Knights.S01E01.1080p.WEB-DL", traceTrue, en, false},
		{"en_model_true_known_fansub", "[SubsPlease] Harbor Knights - 01 (1080p).mkv", traceTrue, en, true},
		{"en_model_false_known_fansub", "[SubsPlease] Harbor Knights - 01 (1080p).mkv", traceFalse, en, true},
		{"en_model_false_non_fansub", "Harbor.Knights.S01E01.1080p.WEB-DL", traceFalse, en, false},
		{"ja_model_true_non_fansub", "Harbor.Knights.S01E01.1080p.WEB-DL", traceTrue, ja, true},
		{"unknown_lang_model_true", "Harbor.Knights.S01E01.1080p.WEB-DL", traceTrue, none, true},
		{"ja_model_false_known_fansub", "[SubsPlease] Harbor Knights - 01 (1080p).mkv", traceFalse, ja, true},
		{"ja_model_false_non_fansub", "Harbor.Knights.S01E01.1080p.WEB-DL", traceFalse, ja, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			require.Equal(t, tc.want, deriveIsAnime(tc.name, tc.trace, tc.lang))
		})
	}
}

func TestDirectEpisodeMetadata(t *testing.T) {
	in := torrentContentInput{ContentType: model.ContentTypeTvShow, Torrent: model.Torrent{Name: "[SubsPlease] Harbor Watch - 14 (1080p).mkv"}}
	tc := buildTorrentContent(in)
	require.Equal(t, model.NewNullUint(14), tc.AnimeAbsoluteEpisode)
	in.Torrent.Name = "Synthetic.Season.S02.1080p"
	in.Attributes.Episodes = model.Episodes{2: {}}
	tc = buildTorrentContent(in)
	require.False(t, tc.AnimeAbsoluteEpisode.Valid)
	require.Equal(t, model.NewNullReleaseGranularity(model.ReleaseGranularitySeason), tc.ReleaseGranularity)
}
