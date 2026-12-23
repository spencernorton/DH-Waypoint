package parsers

import (
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/stretchr/testify/require"
)

func TestParseGameConsoleROMs(t *testing.T) {
	tests := []struct {
		name           string
		torrentName    string
		files          []model.TorrentFile
		wantTitle      string
		wantPlatform   string
		wantLabel      string
		wantRegion     string
		wantTitleID    string
		wantFormat     string
		wantConsoleROM bool
		wantPack       bool
		wantStandalone bool
	}{
		{
			name:           "switch nsp with title id and region",
			torrentName:    "The Legend of Zelda - Tears of the Kingdom [0100F2C0115B6000][v0][USA].nsp",
			wantTitle:      "The Legend of Zelda - Tears of the Kingdom",
			wantPlatform:   GamePlatformSwitch,
			wantLabel:      "Nintendo Switch",
			wantRegion:     "USA",
			wantTitleID:    "0100F2C0115B6000",
			wantFormat:     "nsp",
			wantConsoleROM: true,
		},
		{
			name:        "switch xci with conflicting PC tag still resolves to switch by extension",
			torrentName: "Super Mario Odyssey (USA) (Rev 1) [PC]",
			files: []model.TorrentFile{
				{Path: "Super Mario Odyssey (USA) (Rev 1).xci", Size: 5_700_000_000},
			},
			wantTitle:      "Super Mario Odyssey",
			wantPlatform:   GamePlatformSwitch,
			wantLabel:      "Nintendo Switch",
			wantRegion:     "USA",
			wantFormat:     "xci",
			wantConsoleROM: true,
		},
		{
			name:           "3ds cia",
			torrentName:    "Pokemon Ultra Sun (USA) (En,Ja,Fr,De,Es,It).cia",
			wantTitle:      "Pokemon Ultra Sun",
			wantPlatform:   GamePlatform3DS,
			wantLabel:      "Nintendo 3DS",
			wantRegion:     "USA",
			wantFormat:     "cia",
			wantConsoleROM: true,
		},
		{
			name:           "wii rvz disambiguated from gamecube",
			torrentName:    "Super Mario Galaxy (USA) [Wii].rvz",
			wantTitle:      "Super Mario Galaxy",
			wantPlatform:   GamePlatformWii,
			wantLabel:      "Wii",
			wantRegion:     "USA",
			wantFormat:     "rvz",
			wantConsoleROM: true,
		},
		{
			name:           "raw iso is never classified as console ROM",
			torrentName:    "God of War (USA) [CUSA07408].iso",
			wantTitle:      "God of War",
			wantPlatform:   GamePlatformPS4,
			wantLabel:      "PlayStation 4",
			wantRegion:     "USA",
			wantTitleID:    "CUSA07408",
			wantFormat:     "iso",
			wantConsoleROM: false,
		},
		{
			name:           "ps5 serial resolves ps5",
			torrentName:    "Demon's Souls [PPSA01342] (USA)",
			wantTitle:      "Demon's Souls",
			wantPlatform:   GamePlatformPS5,
			wantLabel:      "PlayStation 5",
			wantRegion:     "USA",
			wantTitleID:    "PPSA01342",
			wantConsoleROM: false,
		},
		{
			name:           "numeric title preserved",
			torrentName:    "Cyberpunk 2077 v2.12 [FitGirl Repack]",
			wantTitle:      "Cyberpunk 2077",
			wantPlatform:   GamePlatformPC,
			wantLabel:      "PC",
			wantConsoleROM: false,
		},
		{
			name:           "standalone update rejected as standalone dlc/update",
			torrentName:    "Elden Ring [Update v1.12] [PC]",
			wantTitle:      "Elden Ring",
			wantPlatform:   GamePlatformPC,
			wantLabel:      "PC",
			wantStandalone: true,
		},
		{
			name:           "base plus dlc edition is NOT standalone update",
			torrentName:    "Hollow Knight + All DLCs [0100633007D48000].nsp",
			wantTitle:      "Hollow Knight",
			wantPlatform:   GamePlatformSwitch,
			wantLabel:      "Nintendo Switch",
			wantTitleID:    "0100633007D48000",
			wantFormat:     "nsp",
			wantConsoleROM: true,
			wantStandalone: false,
		},
		{
			name:         "romset pack flagged",
			torrentName:  "No-Intro Nintendo DS Complete ROM Set (1G1R)",
			wantTitle:    "No-Intro Nintendo DS Complete ROM Set (1G1R)",
			wantPlatform: GamePlatformNDS,
			wantLabel:    "Nintendo DS",
			wantPack:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseGame(tc.torrentName, tc.files)
			require.Equal(t, tc.wantTitle, got.Title)
			require.Equal(t, tc.wantPlatform, got.Platform)
			require.Equal(t, tc.wantLabel, got.PlatformLabel)
			if tc.wantRegion != "" {
				require.Equal(t, tc.wantRegion, got.Region)
			}
			if tc.wantTitleID != "" {
				require.Equal(t, tc.wantTitleID, got.TitleID)
			}
			if tc.wantFormat != "" {
				require.Equal(t, tc.wantFormat, got.Format)
			}
			require.Equal(t, tc.wantConsoleROM, got.IsConsoleROM)
			require.Equal(t, tc.wantPack, got.IsBundleOrPack)
			require.Equal(t, tc.wantStandalone, got.IsStandaloneDLCOrUpdate)
		})
	}
}

func TestParseGameExternalIDsAndGroup(t *testing.T) {
	got := ParseGame("Elden.Ring.2022.{igdb-119133}.[steam-1245620]-RUNE", nil)
	require.Equal(t, "119133", got.IGDBID)
	require.Equal(t, "1245620", got.SteamAppID)
	require.Equal(t, "RUNE", got.ReleaseGroup)
	require.Equal(t, model.Year(2022), got.Year)
	require.Equal(t, "Elden Ring", got.Title)
}

func TestParseGameReviewRegressions(t *testing.T) {
	// P1-6: bare "switch" in title must NOT override explicit [FitGirl Repack] or [PS4].
	ks := ParseGame("Kill Switch [FitGirl Repack]", nil)
	require.Equal(t, GamePlatformPC, ks.Platform)
	sg := ParseGame("Switch Galaxy Ultra [PS4]", nil)
	require.Equal(t, GamePlatformPS4, sg.Platform)

	// P1-6: Wii U and Xbox Series must NOT misclassify as Wii or Xbox.
	wiiu := ParseGame("Super Mario 3D World [Wii U]", nil)
	require.Equal(t, GamePlatformWiiU, wiiu.Platform)
	xsx := ParseGame("Halo Infinite [Xbox Series X]", nil)
	require.Equal(t, GamePlatformXboxSeries, xsx.Platform)

	// P1-3: Switch Base+Update+DLC 13-bit TitleID math & standalone Update/DLC detection.
	baseA, sufA, ok := SwitchBaseTitleID("01007EF00011E000")
	require.True(t, ok)
	require.Equal(t, uint16(0), sufA)
	baseU, sufU, ok := SwitchBaseTitleID("01007EF00011E800")
	require.True(t, ok)
	require.Equal(t, baseA, baseU)
	require.Equal(t, uint16(0x800), sufU)
	baseD, sufD, ok := SwitchBaseTitleID("01007EF00011F001")
	require.True(t, ok)
	require.Equal(t, baseA, baseD)
	require.Equal(t, uint16(0x1001), sufD)

	// Standalone Switch update folder without [UPD] cue still caught by ..800 TitleID!
	updOnly := ParseGame("Super Mario Odyssey (USA)", []model.TorrentFile{
		{Path: "Super Mario Odyssey [0100000000010800][v196608].nsp", Size: 300_000_000},
	})
	require.True(t, updOnly.IsStandaloneDLCOrUpdate)

	// Base + larger update prefers Base TitleID (..000).
	basePlusUpd := ParseGame("Super Mario Odyssey [Base + Update] [UPD]", []model.TorrentFile{
		{Path: "Super Mario Odyssey [0100000000010000][v0].nsp", Size: 2_000_000_000},
		{Path: "Super Mario Odyssey [0100000000010800][v196608].nsp", Size: 3_000_000_000},
	})
	require.Equal(t, "0100000000010000", basePlusUpd.TitleID)
	require.False(t, basePlusUpd.IsStandaloneDLCOrUpdate)

	// P2-2: adjacent format tags strip completely in loop.
	adj := ParseGame("Metroid Dread Decrypted Trimmed.nsp", nil)
	require.Equal(t, "Metroid Dread", adj.Title)
}
