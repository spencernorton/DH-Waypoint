package parsers

import (
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/stretchr/testify/require"
)

func TestAlternateReadings(t *testing.T) {
	const tv, film = model.ContentTypeTvShow, model.ContentTypeMovie
	s := func(season int) model.Episodes { return model.Episodes{}.AddSeason(season) }
	e := func(season, episode int) model.Episodes { return model.Episodes{}.AddEpisode(season, episode) }
	for name, tc := range map[string]struct {
		ct    model.ContentType
		files []string
		want  []Reading
	}{
		"BBC.Synthetic.Orbit.Series.7.2of3.Harbour.720p.HDTV.x264.mkv": {ct: tv, want: []Reading{
			{Title: "Synthetic Orbit", Episodes: e(7, 2)}, {Title: "BBC Synthetic Orbit", Episodes: e(7, 2)}}},
		"Synthetic.Orbit.UK.S01E05.720p.HDTV.x264-GRP": {ct: tv, want: []Reading{
			{Title: "Synthetic Orbit", Episodes: e(1, 5), Country: "GB"}, {Title: "Synthetic Orbit UK", Episodes: e(1, 5)}}},
		"synthetic.orbit.usa.s01e05.720p.hdtv.x264-grp": {ct: tv, want: []Reading{
			{Title: "synthetic orbit", Episodes: e(1, 5), Country: "US"}, {Title: "synthetic orbit usa", Episodes: e(1, 5)}}},
		// A year after the next one is part of the title.
		"Synthetic Orbit 2099 S01E02 Lanterns 720p WEB-DL": {ct: tv, want: []Reading{
			{Title: "Synthetic Orbit 2099", Episodes: e(1, 2)}}},
		"Orbit of Synthetics, The": {ct: tv, want: []Reading{
			{Title: "Orbit of Synthetics, The"}, {Title: "The Orbit of Synthetics"}}},
		// Without a year, half a title is too little.
		"Synthetic Orbit - Part 13 - The Lamplighter": {ct: tv, want: []Reading{{Title: "Synthetic Orbit", Episodes: e(1, 13)}}},
		"Synthetic Orbit Part 12 Lanterns Series 1-2": {ct: tv, want: []Reading{{Title: "Synthetic Orbit", Episodes: s(1).AddSeason(2)}}},
		"Season 09": {ct: tv, files: []string{"Season 09/Synthetic.Orbit.S09E01.mkv", "Season 09/Synthetic.Orbit.S09E02.mkv"},
			want: []Reading{{Title: "Synthetic Orbit", Episodes: s(9)}}},
		"Orbita sintetica - Synthetic Orbit (2012) 1080p H265 ITA ENG.mkv": {ct: film, want: []Reading{
			{Title: "Orbita sintetica Synthetic Orbit", Year: 2012}, {Title: "Orbita sintetica", Year: 2012}, {Title: "Synthetic Orbit", Year: 2012}}},
		"1919 The Lamplighter.mkv":              {ct: film, want: []Reading{{Title: "The Lamplighter", Year: 1919}}},
		"Synthetic.Orbit.EC.(2000).UHD.HDR.mkv": {ct: film, want: []Reading{{Title: "Synthetic Orbit", Year: 2000}, {Title: "Synthetic Orbit EC", Year: 2000}}},
		// Titles use the words of release tags too.
		"Harbour.Web.Stories.S01E02.1080p.WEB.h264-GRP": {ct: tv, want: []Reading{{Title: "Harbour Web Stories", Episodes: e(1, 2)}}},
		"Something.Special.2018.1080p.WEB-DL":           {ct: film, want: []Reading{{Title: "Something Special", Year: 2018}}},
		"Synthetic.Orbit.Special.Edition.2009": {ct: film, want: []Reading{
			{Title: "Synthetic Orbit", Year: 2009}, {Title: "Synthetic Orbit Special Edition", Year: 2009}}},
		"Synthetic.Orbit.Collection.1.06of10.Harbour.720p":          {ct: tv, want: []Reading{{Title: "Synthetic Orbit", Episodes: e(1, 6)}}},
		"[Group] Synthetic Orbit - Harbour (BD 1080p x265) [MULTi]": {ct: tv, want: []Reading{{Title: "Synthetic Orbit Harbour"}}},
		// One film does not name a collection, nor does a title without a number a season.
		"Lamplighter Films":                      {ct: film, files: []string{"Synthetic.Orbit.1994.mkv", "Harbour.Lights.1995.mkv"}},
		"Season 10":                              {ct: tv, files: []string{"Season 10/Harbour Lights.mkv", "Season 10/The Lamplighter.mkv"}},
		"Synthetic Orbit 1080p.mkv":              {ct: film},
		"Synthetic Orbit Duology (1991-1995)":    {ct: film},
		"[Group] 1080p.mkv":                      {ct: tv},
		"Unknown - Harbour Lights (11.04.2024)":  {ct: tv, want: []Reading{{Title: "Unknown Harbour Lights", Year: 2024}, {Title: "Harbour Lights", Year: 2024}}},
		"Synthetic Orbit 2026.03.02 Part 1 720p": {ct: tv, want: []Reading{{Title: "Synthetic Orbit", Year: 2026}}},
	} {
		t.Run(name, func(t *testing.T) {
			torrent := model.Torrent{Name: name}
			for i, f := range tc.files {
				torrent.Files = append(torrent.Files, model.TorrentFile{Index: uint(i), Path: f, Size: 1 << 30})
			}
			require.ElementsMatch(t, tc.want, AlternateReadings(torrent, tc.ct))
		})
	}
}

func TestEpisodesInWords(t *testing.T) {
	for name, want := range map[string]string{
		"Synthetic.Orbit.Saison.2.MULTI.1080p":  "S02",
		"Synthetic Orbit [Series 3]":            "S03",
		"Synthetic Orbit 2nd Season [1080]":     "S02",
		"Synthetic.Orbit.3of8.Harbour.720p.mkv": "S01E03",
		"Synthetic Orbit SE03":                  "S03",
		"Synthetic Orbit":                       "",
		"Synthetic Orbit 2026.03.02 Part 1":     "",
		"Synthetic Orbit Series 10 Episode 5":   "S10E05",
		"Synthetic Orbit Part 2":                "S01E02",
	} {
		require.Equal(t, want, EpisodesInWords(model.Torrent{Name: name}).String(), name)
	}
	pack := []model.TorrentFile{{Path: "1.mkv", Size: 9}, {Path: "2.mkv", Size: 8}, {Path: "sample.mkv", Size: 1}}
	for name, want := range map[string]string{
		"Synthetic Orbit Part 2":     "",
		"Synthetic Orbit 6 of 6":     "",
		"Synthetic Orbit Series 1-4": "S01-04",
	} {
		require.Equal(t, want, EpisodesInWords(model.Torrent{Name: name, Files: pack}).String(), name)
	}
	require.Equal(t, "S01E02", EpisodesInWords(model.Torrent{Name: "Synthetic Orbit Part 2", Files: pack[1:]}).String(), "a sample is no episode")
}
