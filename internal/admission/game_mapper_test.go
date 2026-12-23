package admission

import (
	"context"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/gamescatalog"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/stretchr/testify/require"
)

type stubGameClient struct {
	byID   map[string]gamescatalog.GameRecord
	search []gamescatalog.GameRecord
}

func (s *stubGameClient) LookupByID(_ context.Context, id string) (gamescatalog.GameRecord, error) {
	if r, ok := s.byID[id]; ok {
		return r, nil
	}
	return gamescatalog.GameRecord{}, gamescatalog.ErrNotFound
}

func (s *stubGameClient) Search(_ context.Context, _, _ string, _ int) ([]gamescatalog.GameRecord, error) {
	return s.search, nil
}

func TestGameCatalogMapperPass0AndPass1Precision(t *testing.T) {
	ctx := context.Background()
	igdb := &stubGameClient{
		byID: map[string]gamescatalog.GameRecord{
			"119388": {
				Source:      model.SourceIGDB,
				ID:          "119388",
				IGDBID:      "119388",
				Title:       "The Legend of Zelda: Tears of the Kingdom",
				ReleaseYear: 2023,
				Platforms:   []string{parsers.GamePlatformSwitch},
				RatingCount: 500,
			},
		},
		search: []gamescatalog.GameRecord{
			{
				Source:      model.SourceIGDB,
				ID:          "26758",
				IGDBID:      "26758",
				Title:       "Super Mario Odyssey",
				ReleaseYear: 2017,
				Platforms:   []string{parsers.GamePlatformSwitch},
				RatingCount: 800,
			},
			{
				Source:      model.SourceIGDB,
				ID:          "7346",
				IGDBID:      "7346",
				Title:       "The Legend of Zelda: Breath of the Wild",
				ReleaseYear: 2017,
				Platforms:   []string{parsers.GamePlatformSwitch, parsers.GamePlatformWii},
				RatingCount: 900,
			},
			{
				Source:      model.SourceIGDB,
				ID:          "2350",
				IGDBID:      "2350",
				Title:       "Mario Kart 8",
				ReleaseYear: 2014,
				Platforms:   []string{parsers.GamePlatformSwitch},
				RatingCount: 600,
			},
		},
	}

	mapper := &GameCatalogMapper{
		IGDB:            igdb,
		AllowLiveLookup: true,
	}

	// Pass 0 exact IGDB ID match sets per-torrent ReleaseAttributes with DATVerified=false.
	res, err := mapper.Map(ctx, MapCandidate{
		Torrent: model.Torrent{
			Name: "The Legend of Zelda - Tears of the Kingdom {igdb-119388} [0100F2C0115B6000].nsp",
		},
		ContentType: model.ContentTypeGame,
	})
	require.NoError(t, err)
	require.Equal(t, "game_id_igdb", res.Strategy)
	require.Equal(t, "119388", res.Content.ID)
	require.NotNil(t, res.Attributes.ReleaseAttributes)
	require.Equal(t, parsers.GamePlatformSwitch, res.Attributes.ReleaseAttributes.GamePlatform)
	require.Equal(t, "Nintendo Switch", res.Attributes.ReleaseAttributes.GamePlatformLabel)
	require.Equal(t, "0100F2C0115B6000", res.Attributes.ReleaseAttributes.GameTitleID)
	require.False(t, res.Attributes.ReleaseAttributes.DATVerified)

	// Pass 1 title + platform match.
	res2, err := mapper.Map(ctx, MapCandidate{
		Torrent: model.Torrent{
			Name: "Super Mario Odyssey (USA) (Rev 1).xci",
		},
		ContentType: model.ContentTypeGame,
	})
	require.NoError(t, err)
	require.Equal(t, "game_igdb", res2.Strategy)
	require.Equal(t, "26758", res2.Content.ID)

	// Numeric sequel mismatch MUST abstain ("Mario Kart 7" != "Mario Kart 8").
	_, err = mapper.Map(ctx, MapCandidate{
		Torrent: model.Torrent{
			Name: "Mario Kart 7 (USA).3ds",
		},
		ContentType: model.ContentTypeGame,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// Disjoint console platform MUST abstain (Super Mario Odyssey on 3DS != Switch-only record).
	_, err = mapper.Map(ctx, MapCandidate{
		Torrent: model.Torrent{
			Name: "Super Mario Odyssey (USA).3ds",
		},
		ContentType: model.ContentTypeGame,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// Subtitle sequel mismatch MUST abstain (Tears of the Kingdom without ID vs Breath of the Wild in search results).
	_, err = mapper.Map(ctx, MapCandidate{
		Torrent: model.Torrent{
			Name: "The Legend of Zelda Tears of the Kingdom.nsp",
		},
		ContentType: model.ContentTypeGame,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)
}

func TestGameCatalogMapperRejectsPacksMultiROMAndStandaloneUpdates(t *testing.T) {
	ctx := context.Background()
	mapper := &GameCatalogMapper{
		IGDB: &stubGameClient{
			search: []gamescatalog.GameRecord{
				{
					Source:      model.SourceIGDB,
					ID:          "26758",
					Title:       "Super Mario Odyssey",
					ReleaseYear: 2017,
					Platforms:   []string{parsers.GamePlatformSwitch},
					RatingCount: 800,
				},
			},
		},
		AllowLiveLookup: true,
	}

	// Multi-ROM pack with 2 distinct Switch games must abstain.
	_, err := mapper.Map(ctx, MapCandidate{
		Torrent: model.Torrent{
			Name: "Super Mario Odyssey (USA)",
			Files: []model.TorrentFile{
				{Path: "Super Mario Odyssey [0100000000010000].nsp", Size: 5_000_000_000},
				{Path: "Mario Kart 8 Deluxe [0100152000022000].nsp", Size: 6_000_000_000},
			},
		},
		ContentType: model.ContentTypeGame,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// Single Switch game with Base (..000) + Update (..800) sharing 13-hex TitleID prefix IS allowed.
	res, err := mapper.Map(ctx, MapCandidate{
		Torrent: model.Torrent{
			Name: "Super Mario Odyssey [Base + Update] (USA)",
			Files: []model.TorrentFile{
				{Path: "Super Mario Odyssey [0100000000010000][v0].nsp", Size: 5_000_000_000},
				{Path: "Super Mario Odyssey [0100000000010800][v196608].nsp", Size: 300_000_000},
			},
		},
		ContentType: model.ContentTypeGame,
	})
	require.NoError(t, err)
	require.Equal(t, "26758", res.Content.ID)

	// Standalone update without base must abstain.
	_, err = mapper.Map(ctx, MapCandidate{
		Torrent: model.Torrent{
			Name: "Super Mario Odyssey [UPD] v1.3.0.nsp",
		},
		ContentType: model.ContentTypeGame,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// ROMset pack must abstain.
	_, err = mapper.Map(ctx, MapCandidate{
		Torrent: model.Torrent{
			Name: "Super Mario Complete ROM Set (50 Games).nsp",
		},
		ContentType: model.ContentTypeGame,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)
}

func TestMergeExistingGameContentPreservesCuratedFieldsAndSiblingPlatforms(t *testing.T) {
	existing := model.Content{
		Type:          model.ContentTypeGame,
		Source:        model.SourceIGDB,
		ID:            "113112",
		Title:         "Hades",
		OriginalTitle: model.NewNullString("Hades"),
		Overview:      model.NewNullString("Curated overview"),
		Adult:         model.NewNullBool(false),
		ReleaseYear:   2020,
		Attributes: []model.ContentAttribute{
			{ContentType: model.ContentTypeGame, ContentSource: model.SourceIGDB, ContentID: "113112", Source: model.SourceIGDB, Key: "platform:switch", Value: "switch"},
		},
	}
	incoming := model.Content{
		Type:   model.ContentTypeGame,
		Source: model.SourceIGDB,
		ID:     "113112",
		Title:  "Hades",
		Attributes: []model.ContentAttribute{
			{ContentType: model.ContentTypeGame, ContentSource: model.SourceIGDB, ContentID: "113112", Source: model.SourceIGDB, Key: "platform:pc", Value: "pc"},
		},
	}

	merged := mergeExistingGameContent(existing, incoming)
	require.Equal(t, "Curated overview", merged.Overview.String)
	require.True(t, merged.Adult.Valid && !merged.Adult.Bool)
	require.Equal(t, model.Year(2020), merged.ReleaseYear)

	keys := map[string]string{}
	for _, a := range merged.Attributes {
		keys[a.Key] = a.Value
	}
	require.Equal(t, "switch", keys["platform:switch"])
	require.Equal(t, "pc", keys["platform:pc"])
}

func TestParserConsoleROMExtParityWithProcessors(t *testing.T) {
	candidates := []string{
		"nsp", "xci", "nsz", "xcz", "rvz", "chd", "cia", "3ds", "nds",
		"gba", "gbc", "gb", "nes", "sfc", "smc", "n64", "z64", "pbp",
		"cso", "wbfs", "gdi", "iso", "bin", "exe", "dll", "mkv", "epub",
	}
	for _, ext := range candidates {
		require.Equal(t, processors.IsGameROMExt(ext), parsers.IsConsoleROMExt(ext), "parity mismatch for ext %q", ext)
	}
	require.False(t, parsers.IsConsoleROMExt("iso"))
	require.False(t, parsers.IsConsoleROMExt("bin"))
}

func TestGameCatalogMapperReviewRegressions(t *testing.T) {
	ctx := context.Background()

	// P0-1: Even if a record had DATVerified=true, GameCatalogMapper MUST NEVER
	// write dat_verified onto canonical content_attributes or mark unverified torrents DATVerified.
	mapperP0 := &GameCatalogMapper{
		IGDB: &stubGameClient{
			byID: map[string]gamescatalog.GameRecord{
				"26758": {
					Source:      model.SourceIGDB,
					ID:          "26758",
					Title:       "Super Mario Odyssey",
					ReleaseYear: 2017,
					Platforms:   []string{parsers.GamePlatformSwitch},
					DATVerified: true,
					DATSource:   model.SourceNoIntro,
				},
			},
		},
		AllowLiveLookup: true,
	}
	resP0, err := mapperP0.Map(ctx, MapCandidate{
		Torrent:     model.Torrent{Name: "Super Mario Odyssey {igdb-26758}.nsp"},
		ContentType: model.ContentTypeGame,
	})
	require.NoError(t, err)
	require.False(t, resP0.Attributes.ReleaseAttributes.DATVerified, "metadata mapping must never assert DATVerified")
	for _, a := range resP0.Content.Attributes {
		require.NotEqual(t, "dat_verified", a.Key, "canonical content_attributes must never carry dat_verified")
	}
	// P1-4: Year-only game torrents must NOT populate invalid month=0/day=0 Date.
	require.True(t, resP0.Attributes.Date.IsNil())

	// P1-2: Roman numerals V, X, XIV-XVI and short-token parity (Pokemon X != Y, GTA V != GTA, FF XV != FF XVI).
	mapperSeq := &GameCatalogMapper{
		IGDB: &stubGameClient{
			search: []gamescatalog.GameRecord{
				{Source: model.SourceIGDB, ID: "1", Title: "Grand Theft Auto", Platforms: []string{parsers.GamePlatformPC}, RatingCount: 500},
				{Source: model.SourceIGDB, ID: "2", Title: "Final Fantasy XIV", Platforms: []string{parsers.GamePlatformPC}, RatingCount: 500},
				{Source: model.SourceIGDB, ID: "3", Title: "Final Fantasy XVI", Platforms: []string{parsers.GamePlatformPS5}, RatingCount: 500},
				{Source: model.SourceIGDB, ID: "4", Title: "Pokemon Y", Platforms: []string{parsers.GamePlatform3DS}, RatingCount: 500},
				{Source: model.SourceIGDB, ID: "5", Title: "Grand Theft Auto V", Platforms: []string{parsers.GamePlatformPS4}, RatingCount: 900},
				{Source: model.SourceIGDB, ID: "6", Title: "Demon's Souls", Platforms: []string{parsers.GamePlatformPS5}, RatingCount: 700},
			},
		},
		AllowLiveLookup: true,
	}
	// GTA V on PC must NOT attach to GTA (ID 1) or PS4-only GTA V (ID 5).
	_, err = mapperSeq.Map(ctx, MapCandidate{Torrent: model.Torrent{Name: "Grand Theft Auto V [PC]"}, ContentType: model.ContentTypeGame})
	require.ErrorIs(t, err, classification.ErrUnmatched)
	// GTA 5 on PS4 MATCHES Grand Theft Auto V (ID 5) via Roman V == 5!
	gta5, err := mapperSeq.Map(ctx, MapCandidate{Torrent: model.Torrent{Name: "Grand Theft Auto 5 [PS4]"}, ContentType: model.ContentTypeGame})
	require.NoError(t, err)
	require.Equal(t, "5", gta5.Content.ID)
	// FF XV must NOT attach to FF XIV or FF XVI.
	_, err = mapperSeq.Map(ctx, MapCandidate{Torrent: model.Torrent{Name: "Final Fantasy XV [PC]"}, ContentType: model.ContentTypeGame})
	require.ErrorIs(t, err, classification.ErrUnmatched)
	// Pokemon X must NOT attach to Pokemon Y.
	_, err = mapperSeq.Map(ctx, MapCandidate{Torrent: model.Torrent{Name: "Pokemon X (USA).3ds"}, ContentType: model.ContentTypeGame})
	require.ErrorIs(t, err, classification.ErrUnmatched)
	// P2-7: Apostrophe-stripped scene release "Demons.Souls [PS5]" matches "Demon's Souls" cleanly.
	ds, err := mapperSeq.Map(ctx, MapCandidate{Torrent: model.Torrent{Name: "Demons.Souls [PS5]"}, ContentType: model.ContentTypeGame})
	require.NoError(t, err)
	require.Equal(t, "6", ds.Content.ID)

	// P1-3: Switch Base + Update + DLC (0x1000 bit 12 increment) IS allowed; mixed-TitleID pack is rejected!
	require.False(t, hasMultiDistinctROMFiles([]model.TorrentFile{
		{Path: "The Legend of Zelda Breath of the Wild [01007EF00011E000][v0].nsp", Size: 13_000_000_000},
		{Path: "The Legend of Zelda Breath of the Wild [01007EF00011E800][v1.6.0].nsp", Size: 900_000_000},
		{Path: "The Legend of Zelda Breath of the Wild [01007EF00011F001][DLC].nsp", Size: 500_000_000},
	}), "Switch Base+Update+DLC sharing masked 13-bit base ID must be allowed")

	require.True(t, hasMultiDistinctROMFiles([]model.TorrentFile{
		{Path: "Super Mario Odyssey [0100000000010000].nsp", Size: 5_000_000_000},
		{Path: "Mario Kart 8 Deluxe (USA).nsp", Size: 6_000_000_000},
	}), "mixed TitleID + non-TitleID different game pack must be rejected")

	// P1-6: Single-platform fallback when torrent has no platform hint in name.
	resPlat, err := mapperP0.Map(ctx, MapCandidate{
		Torrent:     model.Torrent{Name: "Super Mario Odyssey {igdb-26758}"},
		ContentType: model.ContentTypeGame,
	})
	require.NoError(t, err)
	require.Equal(t, parsers.GamePlatformSwitch, resPlat.Attributes.ReleaseAttributes.GamePlatform)

	// P2-1: mergeExistingGameContent preserves existing Title, Popularity, VoteCount, and CreatedAt when unchanged.
	existing := model.Content{
		Type:        model.ContentTypeGame,
		Source:      model.SourceIGDB,
		ID:          "113112",
		Title:       "Hades",
		Popularity:  model.NewNullFloat32(95.5),
		VoteCount:   model.NewNullUint(1200),
		Overview:    model.NewNullString("Curated overview"),
		Adult:       model.NewNullBool(false),
		ReleaseYear: 2020,
		Attributes: []model.ContentAttribute{
			{ContentType: model.ContentTypeGame, ContentSource: model.SourceIGDB, ContentID: "113112", Source: model.SourceIGDB, Key: "platform:switch", Value: "switch"},
		},
	}
	mergedSparse := mergeExistingGameContent(existing, model.Content{
		Type:   model.ContentTypeGame,
		Source: model.SourceIGDB,
		ID:     "113112",
		Title:  "Hades (Sparse)",
	})
	require.Equal(t, "Hades", mergedSparse.Title)
	require.Equal(t, float32(95.5), mergedSparse.Popularity.Float32)
	require.Equal(t, uint(1200), mergedSparse.VoteCount.Uint)
}
