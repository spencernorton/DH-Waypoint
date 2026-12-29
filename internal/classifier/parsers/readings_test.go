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

func TestHasPartNameAfterYear(t *testing.T) {
	t.Parallel()
	for _, accepted := range []string{
		"Harbor.Lights.2019.Retail.1080p.BluRay.x264-GRP",
		"Harbor.Lights.2019.Custom.1080p.BluRay.x264-GRP",
		"Harbor.Lights.2019.Festival.1080p.WEB-DL",
		"Harbor.Lights.1999.25th.Anniversary.1080p.BluRay",
		"Harbor.Lights.1999.25th.Anniversary.Edition.1080p.BluRay",
		"Harbor.Lights.1999.Anniversary.Edition.1080p.BluRay",
		"Orbita Sintetica 2012 AKA Synthetic Orbit 1080p BluRay",
		"Orbita.Sintetica.2012.a.k.a.Synthetic.Orbit.1080p.BluRay",
		"Orbita Sintetica 2012 Extended AKA Synthetic Orbit 1080p",
		// A few unknown words are a channel, a group or an actor.
		"Orbita Sintetica 2012 Osaka 1080p",
		"Orbita Sintetica 2012 Extra Words AKA Synthetic Orbit 1080p",
		"Harbor Lights 2019 Mira Vance Drama 720p",
		"Harbor.Lights.2019.COMPLETE.UHD.BLURAY-GRP",
		"Harbor.Lights.2019.IMAX.Enhanced.2160p.WEB-DL",
		"Harbor Lights 2019 HDTVRip IPTV 2xMVO DVO AVO ENG ORIG",
		"Harbor.Lights.2009.R5.XviD-GRP",
		"Harbor.Lights.2019.Open.Matte.1080p.WEB-DL.DDP5.1-GP",
		"Harbor Lights 2019 Final Cut 1080p",
		"Harbor.Lights.2019.DVDRip.XviD-EPiSODE",
		"Harbor Lights 1949 Theatrical Serial Chapters 01 to 15",
		// Words before the year belong to the title, in any other script too.
		"A Season of Matches 1980 1080p",
		"Harbor Lights 2019 \u0422\u0438\u0445\u0430\u044f \u0433\u0430\u0432\u0430\u043d\u044c \u0438 \u0441\u0442\u0430\u0440\u044b\u0439 \u043c\u0430\u044f\u043a \u0443 \u043c\u043e\u0440\u044f 1080p",
		"2019 Harbor Lights The Long Way Home 1080p",
	} {
		require.False(t, HasPartNameAfterYear(accepted), "should accept %q", accepted)
	}
	for _, rejected := range []string{
		"Harbor Lights 2019 The Long Way Home 1080p",
		"Harbor Racing 2025 Stage Four Highlights Northport 1080p",
		"Harbor Racing 2025 1080p R17 Northport",
		"Harbor Racing 2025 05GP Northport 1080p",
		"Harbor.Open.2025.Men's.Singles.1080p",
		"Harbor.Cup.2025.Harbor.vs.Northport.720p",
		"Harbor Cup 2025 1st Test 720p",
		"Harbor Tour 2025 Stage 12 1080p",
		"Harbor Lights 2019 Season One 1080p",
		"Harbor Lights 2019 1080p All Episodes",
		"Harbor Lights 2019+-+Episode+194+-+Northport",
		"Harbor Lights (2019) [BD 1080p] [Batch]",
	} {
		require.True(t, HasPartNameAfterYear(rejected), "should reject %q", rejected)
	}
}

func TestHasEventBroadcastMarker(t *testing.T) {
	t.Parallel()
	for _, blocked := range []string{
		"Harbor Racing 2025 1080p Round 17 Race",
		"Harbor Racing 2025 1080p Round17",
		"Harbor.Racing.2025.Round_04.Qualifying.720p",
		"Harbor.League.2025.1080p.Matchday.12.WEB-DL",
		"Harbor.League.2025.Gameweek-05.1080p",
		"Harbor.League.2025.Matchweek8.720p",
		"Harbor.Racing.2025.Northport.Grand.Prix.1080p",
		"Harbor.Racing.2025.1080p.GrandPrix-GRP",
		"Harbor.Racing.2025.1080p.Qualifying.x264",
		"Harbor.Racing.2025.FP1.1080p",
		"Harbor.Racing.2025.1080p.FP.4.WEB-DL",
		"Harbor.Racing.2025.Free.Practice.2.1080p",
		"Harbor.Racing.2025.FreePracticeThree.1080p",
		"Harbor.Racing.2025.Practice.One.720p",
		"Harbor.Racing.2025.1080p.Race.2.x264",
		"Harbor.Racing.2025.RaceTwo.1080p",
		"Harbor.Racing.2025.Pre-Race.1080p",
		"Harbor.Racing.2025.PostQualifying.720p",
		"Harbor.Racing.2025.Post.Sprint.1080p",
		"Harbor.Cup.2025.Semi-Final.1080p",
		"Harbor.Cup.2025.1080p.Quarterfinals.WEB-DL",
		"Harbor Racing 2026 Stage Four Highlights 1080p",
	} {
		require.True(t, HasEventBroadcastMarker(blocked), "expected broadcast marker in %q", blocked)
	}
	for _, allowed := range []string{
		"Ready.Player.One.2018.RACE.PROPER.2160p.UHD.BluRay.x265-GRP",
		"Evil Dead Rise (2023) English 1080p HQ SPrint x264",
		"Being.There.1979.720p.BluRay.x264-GP",
		"Grand Prix 1966 1080p",
		"Another Round 2020 1080p",
		"Harbor.Lights.2020.1080p.Around.10.x264",
		"Harbor.Lights.2020.Spotlight.1080p",
		"Harbor.Lights.2020.FP10.1080p",
	} {
		require.False(t, HasEventBroadcastMarker(allowed), "unexpected broadcast marker in %q", allowed)
	}
}
