package curation

import (
	"encoding/json"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/stretchr/testify/require"
)

func floatPtr(v float64) *float64 { return &v }

func TestDefaultPolicyCompiles(t *testing.T) {
	cp, err := NormalizeAndCompile(DefaultPolicy())
	require.NoError(t, err)
	require.True(t, cp.Policy.Enabled)
	require.Equal(t, ForeignPolicyRequireDubEvidence, cp.Policy.ForeignPolicy)
	require.True(t, cp.Policy.TMDBExcludeAdultSearch)
}

func TestValidationRejectsBadPolicies(t *testing.T) {
	t.Run("invalid regex", func(t *testing.T) {
		p := DefaultPolicy()
		p.DubEvidencePatterns = []string{"[unclosed"}
		_, err := NormalizeAndCompile(p)
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid regex")
	})

	t.Run("invalid foreign_policy", func(t *testing.T) {
		p := DefaultPolicy()
		p.ForeignPolicy = "strict_unknown"
		_, err := NormalizeAndCompile(p)
		require.Error(t, err)
	})

	t.Run("adult_p out of range", func(t *testing.T) {
		p := DefaultPolicy()
		p.MaxAdultP = 1.5
		_, err := NormalizeAndCompile(p)
		require.Error(t, err)
	})

	t.Run("malformed tmdb id", func(t *testing.T) {
		p := DefaultPolicy()
		p.BlockedTMDBIDs = []string{"movie:not-a-number"}
		_, err := NormalizeAndCompile(p)
		require.Error(t, err)
	})

	t.Run("normalizes tv alias", func(t *testing.T) {
		p := DefaultPolicy()
		p.BlockedTMDBIDs = []string{"TV:8448", "movie:709352", "8448"}
		cp, err := NormalizeAndCompile(p)
		require.NoError(t, err)
		require.Equal(t, []string{"tv_show:8448", "movie:709352", "8448"}, cp.Policy.BlockedTMDBIDs)
	})
}

func TestEvaluatePostMap_EnglishAndForeignDubBalance(t *testing.T) {
	cp, err := NormalizeAndCompile(DefaultPolicy())
	require.NoError(t, err)

	tests := []struct {
		name       string
		in         PostMapInput
		wantAllow  bool
		wantDub    bool
		wantReason string
	}{
		{
			name: "mainstream English movie kept",
			in: PostMapInput{
				ReleaseName:      "Daddys.Home.2.2017.1080p.BluRay.x264-SPARKS",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "419680",
				Title:            "Daddy's Home 2",
				OriginalLanguage: "en",
				VoteCount:        3900,
			},
			wantAllow: true,
		},
		{
			name: "Vin Diesel xXx action movie spared from explicit xxx rule",
			in: PostMapInput{
				ReleaseName:      "[ www.Torrenting.com ] - xXx 2002 DVDRip Xvid AC3 DiVERSiTY",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "7451",
				Title:            "xXx",
				OriginalLanguage: "en",
				VoteCount:        4940,
			},
			wantAllow: true,
		},
		{
			name: "legitimate TV shows with playboy/hustler/nsfw words spared",
			in: PostMapInput{
				ReleaseName:      "The.Playboy.Murders.S03E05.720p.HEVC.x265-MeGusta",
				ContentType:      model.ContentTypeTvShow,
				ContentID:        "218982",
				Title:            "The Playboy Murders",
				OriginalLanguage: "en",
				VoteCount:        9,
			},
			wantAllow: true,
		},
		{
			name: "classic horror with seduces in overview spared",
			in: PostMapInput{
				ReleaseName:      "Trilogy.of.Terror.1975.1080p.BluRay.x264",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "38783",
				Title:            "Trilogy of Terror",
				OriginalLanguage: "en",
				VoteCount:        188,
				Overview:         "A horror anthology containing three stories: a female college professor is aggressively pursued.",
			},
			wantAllow: true,
		},
		{
			name: "high-vote mainstream R-rated film about adult industry spared",
			in: PostMapInput{
				ReleaseName:      "X.2022.1080p.BluRay.x264-YTS.MX",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "760104",
				Title:            "X",
				OriginalLanguage: "en",
				VoteCount:        4267,
				Overview:         "In 1979, a group of young filmmakers set out to make an adult film in rural Texas.",
			},
			wantAllow: true,
		},
		{
			name: "foreign movie without English dub dropped (YTS English title)",
			in: PostMapInput{
				ReleaseName:      "Pandora (2016) [1080p] [BluRay] [YTS.AM]",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "405774",
				Title:            "Pandora",
				OriginalTitle:    "판도라",
				OriginalLanguage: "ko",
				VoteCount:        520,
			},
			wantAllow:  false,
			wantReason: "foreign_no_english_dub",
		},
		{
			name: "foreign horror without English dub dropped",
			in: PostMapInput{
				ReleaseName:      "Corpse.Prison.Part.One.2017.1080p.BluRay.x264",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "471111",
				Title:            "Corpse Prison: Part 1",
				OriginalLanguage: "ja",
				VoteCount:        35,
			},
			wantAllow:  false,
			wantReason: "foreign_no_english_dub",
		},
		{
			name: "foreign bare .DUB. soap opera dropped (not Western DUBBED)",
			in: PostMapInput{
				ReleaseName:      "Hercai.S03.DUB.WEBRip.1080p",
				ContentType:      model.ContentTypeTvShow,
				ContentID:        "87400",
				Title:            "Hercai",
				OriginalLanguage: "tr",
				VoteCount:        180,
			},
			wantAllow:  false,
			wantReason: "foreign_no_english_dub",
		},
		{
			name: "foreign movie WITH Western DUBBED tag kept as English dub",
			in: PostMapInput{
				ReleaseName:      "All.Quiet.on.the.Western.Front.2022.DUBBED.720p.NF.WEBRip.900MB.x264-GalaxyRG[TGx]",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "49046",
				Title:            "All Quiet on the Western Front",
				OriginalLanguage: "de",
				VoteCount:        3900,
			},
			wantAllow: true,
			wantDub:   true,
		},
		{
			name: "Chinese action movie with DUBBED kept",
			in: PostMapInput{
				ReleaseName:      "Ride.On.2023.DUBBED.1080p.WEBRip.1400MB.DD5.1.x264-GalaxyRG[TGx]",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "930094",
				Title:            "Ride On",
				OriginalLanguage: "zh",
				VoteCount:        320,
			},
			wantAllow: true,
			wantDub:   true,
		},
		{
			name: "YTS Godzilla [DUBBED] kept",
			in: PostMapInput{
				ReleaseName:      "Godzilla Vs. Biollante (1989) [DUBBED] [720p] [BluRay] [YTS.MX]",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "18289",
				Title:            "Godzilla vs. Biollante",
				OriginalLanguage: "ja",
				VoteCount:        310,
			},
			wantAllow: true,
			wantDub:   true,
		},
		{
			name: "Anime with explicit [English Dub] kept",
			in: PostMapInput{
				ReleaseName:      "[Yameii] Frieren - Beyond Journey's End - S01 [English Dub] [CR WEB-DL 1080p]",
				ContentType:      model.ContentTypeTvShow,
				ContentID:        "209867",
				Title:            "Frieren: Beyond Journey's End",
				OriginalLanguage: "ja",
				VoteCount:        600,
			},
			wantAllow: true,
			wantDub:   true,
		},
		{
			name: "Anime with Dual Audio (ENG+JAP) kept",
			in: PostMapInput{
				ReleaseName:      "Kite 1998 UNCUT DVDRip Dual Audio (ENG+JAP) LKRG",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "19257",
				Title:            "Kite",
				OriginalLanguage: "ja",
				VoteCount:        290,
			},
			wantAllow: true,
			wantDub:   true,
		},
		{
			name: "English-spoken co-production on default AllowedTMDBIDs kept (The Fifth Element)",
			in: PostMapInput{
				ReleaseName:      "The.Fifth.Element.1997.1080p.BluRay.x264-YTS.MX",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "18",
				Title:            "The Fifth Element",
				OriginalLanguage: "fr",
				VoteCount:        12310,
			},
			wantAllow: true,
			wantDub:   false,
		},
		{
			name: "Russian MegaPeer dub of English movie dropped",
			in: PostMapInput{
				ReleaseName:      "The.Mean.One.2022.Dub.BDRip.1.46Gb.MegaPeer",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "1034541",
				Title:            "The Mean One",
				OriginalLanguage: "en",
				VoteCount:        400,
			},
			wantAllow:  false,
			wantReason: "foreign_dub_group",
		},
		{
			name: "Russian NewStudio dub of Resident Evil dropped",
			in: PostMapInput{
				ReleaseName:      "Resident Evil_(s01)_NewStudio_1080p",
				ContentType:      model.ContentTypeTvShow,
				ContentID:        "108296",
				Title:            "Resident Evil",
				OriginalLanguage: "en",
				VoteCount:        850,
			},
			wantAllow:  false,
			wantReason: "foreign_dub_group",
		},
		{
			name: "Polish Lektor dub of Hunger Games dropped",
			in: PostMapInput{
				ReleaseName:      "The.Hunger.Games.2012.540p.NF.WEBRip.DDP5.1.x264.Lektor.&.Napisy.PL-vantablack",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "70160",
				Title:            "The Hunger Games",
				OriginalLanguage: "en",
				VoteCount:        21000,
			},
			wantAllow:  false,
			wantReason: "foreign_dub_group",
		},
		{
			name: "Hindi Dubbed foreign release NOT admitted as Western DUBBED",
			in: PostMapInput{
				ReleaseName:      "Some.Film.2024.Hindi.Dubbed.1080p.WEB-DL",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "999999",
				Title:            "Some Film",
				OriginalLanguage: "ta",
				VoteCount:        50,
			},
			wantAllow:  false,
			wantReason: "foreign_audio_marker",
		},
		{
			name: "3D hentai Umemaro dropped via explicit_adult_pattern",
			in: PostMapInput{
				ReleaseName:      "[Umemaro 3D] Friends",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "115786",
				Title:            "The Friends",
				OriginalLanguage: "ja",
				VoteCount:        23,
				AdultP:           floatPtr(0.327),
			},
			wantAllow:  false,
			wantReason: "explicit_adult_pattern",
		},
		{
			name: "Softcore title Sexual Incantations dropped",
			in: PostMapInput{
				ReleaseName:      "www.Torrenting.com - Sexual Incantations (2006) 720p WEBRip-LAMA",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "709352",
				Title:            "Sexual Incantations",
				OriginalLanguage: "en",
				VoteCount:        4,
			},
			wantAllow:  false,
			wantReason: "softcore_title",
		},
		{
			name: "Softcore Cinemax title Hotel Erotica dropped",
			in: PostMapInput{
				ReleaseName:      "HOTEL EROTICA",
				ContentType:      model.ContentTypeTvShow,
				ContentID:        "8448",
				Title:            "Hotel Erotica",
				OriginalLanguage: "en",
				VoteCount:        6,
			},
			wantAllow:  false,
			wantReason: "explicit_adult_pattern",
		},
		{
			name: "Low-vote pornographic drama Muse dropped via softcore_overview",
			in: PostMapInput{
				ReleaseName:      "Muse.S01.1080p.WEB-DL.x264",
				ContentType:      model.ContentTypeTvShow,
				ContentID:        "216855",
				Title:            "Muse",
				OriginalLanguage: "en",
				VoteCount:        1,
				Overview:         "Muse is a pornographic drama series written and directed by an adult filmmaker.",
			},
			wantAllow:  false,
			wantReason: "softcore_overview",
		},
		{
			name: "Low-vote high adult_p dropped via low_vote_adult_probability",
			in: PostMapInput{
				ReleaseName:      "Lust.Connection.1995.DVDRip",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "888888",
				Title:            "Lust Connection",
				OriginalLanguage: "en",
				VoteCount:        11,
				AdultP:           floatPtr(0.46),
			},
			wantAllow:  false,
			wantReason: "low_vote_adult_probability",
		},
		{
			name: "Legit low-vote movie with moderate adult_p spared without over-correction",
			in: PostMapInput{
				ReleaseName:      "Terry.Pratchetts.Hogfather.2006.DVDRip",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "11910",
				Title:            "Hogfather",
				OriginalLanguage: "en",
				VoteCount:        185,
				AdultP:           floatPtr(0.31),
			},
			wantAllow: true,
		},
		{
			name: "Explicit porn title mis-mapped with EngDub still dropped",
			in: PostMapInput{
				ReleaseName:      "Deep-Throat-1972-VhsRip-EngDub",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "49222",
				Title:            "Lady Whirlwind",
				OriginalLanguage: "zh",
				VoteCount:        20,
				AdultP:           floatPtr(0.045),
			},
			wantAllow:  false,
			wantReason: "explicit_adult_pattern",
		},
		{
			name: "High-vote mainstream movie with adult_p 0.46 spared by low-vote gate",
			in: PostMapInput{
				ReleaseName:      "How.to.Train.Your.Dragon.2010.1080p.BluRay.x264",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "10191",
				Title:            "How to Train Your Dragon",
				OriginalLanguage: "en",
				VoteCount:        13000,
				AdultP:           floatPtr(0.46),
			},
			wantAllow: true,
		},
		{
			name: "Non-Latin Hangul title dropped",
			in: PostMapInput{
				ReleaseName:      "겨울 나그네 Winter.Wanderer.1986.1080p",
				ContentType:      model.ContentTypeMovie,
				ContentID:        "123456",
				Title:            "Winter Wanderer",
				OriginalLanguage: "ko",
				VoteCount:        15,
			},
			wantAllow:  false,
			wantReason: "non_latin_script",
		},
		{
			name: "Non-Latin anime WITH explicit English Dub carved out",
			in: PostMapInput{
				ReleaseName:      "[Group] 葬送のフリーレン Frieren [English Dub] 1080p",
				ContentType:      model.ContentTypeTvShow,
				ContentID:        "209867",
				Title:            "Frieren",
				OriginalLanguage: "ja",
				VoteCount:        600,
			},
			wantAllow: true,
			wantDub:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := cp.EvaluatePostMap(tc.in)
			require.Equal(t, tc.wantAllow, d.Allowed, "reason=%s detail=%s", d.Reason, d.MatchedDetail)
			require.Equal(t, tc.wantDub, d.EnglishDub)
			if !tc.wantAllow {
				require.Equal(t, tc.wantReason, d.Reason)
			}
		})
	}
}

func TestParseAdultPFromTraceAndAppResults(t *testing.T) {
	trace := json.RawMessage(`{"audio_language":"english","neural_heads":{"adult_p":0.3273}}`)
	p := ParseAdultPFromTrace(trace)
	require.NotNil(t, p)
	require.InDelta(t, 0.3273, *p, 0.0001)

	arr := []byte(`[{"result":{"processor":{"id":"tracker-liveness"}}},{"result":{"processor":{"id":"armiger-ultra"},"trace":{"neural_heads":{"adult_p":0.41}}}}]`)
	p2 := extractAdultPFromAppResults(arr)
	require.NotNil(t, p2)
	require.InDelta(t, 0.41, *p2, 0.0001)
}
