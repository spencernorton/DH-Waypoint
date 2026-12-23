package parsers

import (
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/stretchr/testify/require"
)

func TestNoiseV2PrefixGluedYearEditionAndGenericFolderFallback(t *testing.T) {
	cases := []struct {
		name      string
		torrent   model.Torrent
		wantTitle string
		wantYear  model.Year
		wantType  model.ContentType
		wantEps   string
	}{
		{
			name:      "from bracket site prefix",
			torrent:   model.Torrent{Name: "From [ExampleTracker] - The.Matrix.1999.1080p.BluRay.x264"},
			wantTitle: "The Matrix",
			wantYear:  1999,
			wantType:  model.ContentTypeMovie,
		},
		{
			name:      "underscore glued year",
			torrent:   model.Torrent{Name: "Interstellar_2014_2160p_HDR_x265"},
			wantTitle: "Interstellar",
			wantYear:  2014,
			wantType:  model.ContentTypeMovie,
		},
		{
			name:      "trailing edition stripped from base title",
			torrent:   model.Torrent{Name: "Aliens.Special.Edition.1986.1080p.BluRay"},
			wantTitle: "Aliens",
			wantYear:  1986,
			wantType:  model.ContentTypeMovie,
		},
		{
			name: "generic Season folder falls back to largest video file",
			torrent: model.Torrent{
				Name: "Season 1",
				Files: []model.TorrentFile{
					{Path: "README.txt", Size: 1024},
					{Path: "Sample/sample.mkv", Size: 15_000_000},
					{Path: "Airwolf.S01E01.Shadow.of.the.Hawks.1080p.BluRay.mkv", Size: 2_500_000_000},
				},
			},
			wantTitle: "Airwolf",
			wantYear:  0,
			wantType:  model.ContentTypeTvShow,
			wantEps:   "S01E01",
		},
		{
			name: "one of several episodes stands for the whole season",
			torrent: model.Torrent{
				Name: "Season 1",
				Files: []model.TorrentFile{
					{Path: "Airwolf.S01E01.Shadow.of.the.Hawks.1080p.BluRay.mkv", Size: 2_500_000_000},
					{Path: "Airwolf.S01E02.Daddys.Gone.A.Huntn.1080p.BluRay.mkv", Size: 1_300_000_000},
				},
			},
			wantTitle: "Airwolf",
			wantType:  model.ContentTypeTvShow,
			wantEps:   "S01",
		},
		{
			name: "generic Season 8 folder falls back to X-Files episode filename",
			torrent: model.Torrent{
				Name: "Season 8",
				Files: []model.TorrentFile{
					{Path: "The.X-Files.S08E01.Within.720p.WEB-DL.mkv", Size: 1_200_000_000},
				},
			},
			wantTitle: "The X Files",
			wantYear:  0,
			wantType:  model.ContentTypeTvShow,
			wantEps:   "S08E01",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attrs, err := ParseVideoContentWithOptions(tc.torrent, classification.Result{}, ParseOptions{NoiseV2: true})
			require.NoError(t, err)
			require.True(t, attrs.BaseTitle.Valid)
			require.Equal(t, tc.wantTitle, attrs.BaseTitle.String)
			require.Equal(t, tc.wantYear, attrs.Date.Year)
			require.True(t, attrs.ContentType.Valid)
			require.Equal(t, tc.wantType, attrs.ContentType.ContentType)
			require.Equal(t, tc.wantEps, StoredEpisodes(tc.torrent, attrs.Episodes).String())
		})
	}
}
