package adapter

import (
	"encoding/xml"
	"strings"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/stretchr/testify/require"
)

func TestEffectiveSearchQueryMusicAudioBookParams(t *testing.T) {
	t.Parallel()

	require.Equal(t, "Pink Floyd Dark Side 1973", effectiveSearchQuery(torznab.SearchRequest{
		Type:   torznab.FunctionMusic,
		Artist: "Pink Floyd",
		Album:  "Dark Side",
		Year:   model.NewNullInt(1973),
	}))
	require.Equal(t, "Pink Floyd Dark Side", effectiveSearchQuery(torznab.SearchRequest{
		Type:   torznab.FunctionAudio,
		Query:  "Pink Floyd",
		Artist: "pink floyd",
		Album:  "Dark Side",
	}))
	require.Equal(t, "Frank Herbert Dune 1965", effectiveSearchQuery(torznab.SearchRequest{
		Type:   torznab.FunctionBook,
		Author: "Frank Herbert",
		Title:  "Dune",
		Year:   model.NewNullInt(1965),
	}))
}

func TestEffectiveSearchQueryDeduplicatesStructuredTVFilters(t *testing.T) {
	t.Parallel()

	season := model.NewNullInt(2)
	episode := model.NewNullInt(4)
	for _, tt := range []struct {
		name    string
		query   string
		season  model.NullInt
		episode model.NullInt
		want    string
	}{
		{"bare season", "Fictional Show S02", season, model.NullInt{}, "Fictional Show"},
		{"dotted compact sXXeYY", "Fictional.Show.s02e04", season, episode, "Fictional.Show"},
		{"bare season with structured episode", "Fictional Show S02", season, episode, "Fictional Show"},
		{"dotted S02.E04", "Fictional Show S02.E04", season, episode, "Fictional Show"},
		{"dotted title with S02.E04", "Fictional.Show.S02.E04", season, episode, "Fictional.Show"},
		{"underscored S02_E04", "Fictional Show S02_E04", season, episode, "Fictional Show"},
		{"spaced S02 E04", "Fictional Show S02 E04", season, episode, "Fictional Show"},
		{"x-format 2x04", "Fictional Show 2x04", season, episode, "Fictional Show"},
		{"x-format dotted 02X04", "Fictional.Show.02X04", season, episode, "Fictional.Show"},
		{"season word Season 2", "Fictional Show Season 2", season, model.NullInt{}, "Fictional Show"},
		{"season word with structured episode", "Fictional Show Season 02", season, episode, "Fictional Show"},
		{"season word dotted", "Fictional.Show.Season.2", season, model.NullInt{}, "Fictional.Show"},
		{"mismatched bare season", "Fictional Show S01", season, model.NullInt{}, "Fictional Show S01"},
		{"S02E04 without structured episode", "Fictional Show S02E04", season, model.NullInt{}, "Fictional Show S02E04"},
		{"S02.E04 without structured episode", "Fictional Show S02.E04", season, model.NullInt{}, "Fictional Show S02.E04"},
		{"S02_E04 without structured episode", "Fictional Show S02_E04", season, model.NullInt{}, "Fictional Show S02_E04"},
		{"S02 E04 without structured episode", "Fictional Show S02 E04", season, model.NullInt{}, "Fictional Show S02 E04"},
		{"2x04 without structured episode", "Fictional Show 2x04", season, model.NullInt{}, "Fictional Show 2x04"},
		{"mismatched S02E05", "Fictional Show S02E05", season, episode, "Fictional Show S02E05"},
		{"mismatched S02.E05", "Fictional Show S02.E05", season, episode, "Fictional Show S02.E05"},
		{"mismatched 2x05", "Fictional Show 2x05", season, episode, "Fictional Show 2x05"},
		{"mismatched 1x04", "Fictional Show 1x04", season, episode, "Fictional Show 1x04"},
		{"mismatched Season 1", "Fictional Show Season 1", season, model.NullInt{}, "Fictional Show Season 1"},
		{"multi-episode S02E04E05 kept", "Fictional Show S02E04E05", season, episode, "Fictional Show S02E04E05"},
		{"no structured season", "Fictional Show S02", model.NullInt{}, model.NullInt{}, "Fictional Show S02"},
		{"empty title S02 kept", "S02", season, model.NullInt{}, "S02"},
		{"empty title S02.E04 kept", "S02.E04", season, episode, "S02.E04"},
		{"empty title 2x04 kept", "2x04", season, episode, "2x04"},
		{"empty title Season 2 kept", "Season 2", season, model.NullInt{}, "Season 2"},
		{"non-trailing S02 kept", "Fictional Show S02 WEB-DL", season, model.NullInt{}, "Fictional Show S02 WEB-DL"},
		{"non-trailing Season 2 kept", "Fictional Show Season 2 WEB-DL", season, model.NullInt{}, "Fictional Show Season 2 WEB-DL"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, effectiveSearchQuery(torznab.SearchRequest{
				Type: torznab.FunctionTV, Query: tt.query, Season: tt.season, Episode: tt.episode,
			}), tt.query)
		})
	}

	require.Equal(t, "Fictional Show S02", effectiveSearchQuery(torznab.SearchRequest{
		Type: torznab.FunctionMovie, Query: "Fictional Show S02", Season: season,
	}))
	require.Equal(t, "Fictional Show Season 2", effectiveSearchQuery(torznab.SearchRequest{
		Type: torznab.FunctionMovie, Query: "Fictional Show Season 2", Season: season,
	}))
	require.Equal(t, "Fictional Show 2x04", effectiveSearchQuery(torznab.SearchRequest{
		Type: torznab.FunctionTV, Query: "Fictional Show 2x04", Season: season, Episode: episode,
		AirDate: model.Date{Year: 2025, Month: 1, Day: 15},
	}))
}

func TestSearchOptionsAcceptAudioAndYear(t *testing.T) {
	t.Parallel()

	for _, req := range []torznab.SearchRequest{
		{Type: torznab.FunctionAudio, Artist: "Bach", Album: "Suites"},
		{Type: torznab.FunctionMusic, Artist: "Miles Davis", Year: model.NewNullInt(1959)},
		{Type: torznab.FunctionBook, Author: "Ursula Le Guin", Title: "Earthsea"},
		{Type: torznab.FunctionMovie, Query: "Dune", Year: model.NewNullInt(2021)},
		{Type: torznab.FunctionTV, Query: "Andor", Year: model.NewNullInt(2022)},
	} {
		opts, err := searchRequestToQueryOptions(req)
		require.NoError(t, err, "type=%s", req.Type)
		require.NotEmpty(t, opts, "type=%s", req.Type)
	}
}

func TestTorznabResultEmitsFreeleechAndZeroTotalResponse(t *testing.T) {
	t.Parallel()

	emptyRes := torrentContentResultToTorznabResult(torznab.SearchRequest{
		Profile: torznab.ProfileDefault,
	}, search.TorrentContentResult{}, false)
	rawXML, err := emptyRes.XML()
	require.NoError(t, err)
	xmlStr := string(rawXML)
	require.Contains(t, xmlStr, `offset="0"`)
	require.Contains(t, xmlStr, `total="0"`)

	item := torrentContentResultItemToTorznabResultItem(search.TorrentContentResultItem{
		TorrentContent: model.TorrentContent{
			Torrent: model.Torrent{
				Name: "Example.Movie.2024.1080p.mkv",
				Size: 1024,
			},
		},
	}, false)
	attrs := make(map[string]string, len(item.TorznabAttrs))
	for _, a := range item.TorznabAttrs {
		attrs[a.AttrName] = a.AttrValue
	}
	require.Equal(t, "0", attrs[torznab.AttrDownloadVolumeFactor])
	require.Equal(t, "1", attrs[torznab.AttrUploadVolumeFactor])

	// Verify caps advertise audio, artist/album, author/title, and year.
	caps := torznab.ProfileDefault.Caps()
	capsBytes, err := xml.Marshal(caps)
	require.NoError(t, err)
	require.Equal(t, "yes", caps.Searching.AudioSearch.Available)
	require.True(t, strings.Contains(caps.Searching.MovieSearch.SupportedParams, "year"))
	require.True(t, strings.Contains(caps.Searching.TvSearch.SupportedParams, "year"))
	require.True(t, strings.Contains(caps.Searching.MusicSearch.SupportedParams, "artist,album,year"))
	require.True(t, strings.Contains(caps.Searching.BookSearch.SupportedParams, "author,title,year"))
	require.Contains(t, string(capsBytes), `audio-search available="yes"`)
}
