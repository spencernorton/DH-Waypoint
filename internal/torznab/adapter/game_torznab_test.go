package adapter

import (
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/stretchr/testify/require"
)

func TestTorznabConsoleCategoriesAndPlatformMapping(t *testing.T) {
	// Verify Caps advertise Console (1000) with exact subcategories including 1090 and 1180.
	caps := torznab.ProfileDefault.Caps()
	var foundConsole *torznab.Category
	for i := range caps.Categories.Categories {
		if caps.Categories.Categories[i].ID == 1000 {
			foundConsole = &caps.Categories.Categories[i]
			break
		}
	}
	require.NotNil(t, foundConsole)
	subIDs := make(map[int]string, len(foundConsole.Subcat))
	for _, sc := range foundConsole.Subcat {
		subIDs[sc.ID] = sc.Name
	}
	require.Equal(t, "Console/NDS", subIDs[1010])
	require.Equal(t, "Console/PSP", subIDs[1020])
	require.Equal(t, "Console/Wii", subIDs[1030])
	require.Equal(t, "Console/Xbox", subIDs[1040])
	require.Equal(t, "Console/Xbox 360", subIDs[1050])
	require.Equal(t, "Console/PS3", subIDs[1080])
	require.Equal(t, "Console/Other", subIDs[1090])
	require.Equal(t, "Console/3DS", subIDs[1110])
	require.Equal(t, "Console/Xbox One", subIDs[1140])
	require.Equal(t, "Console/PS4", subIDs[1180])

	ih := protocol.MustParseInfoHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")

	makeItem := func(name, platform string, datVerified bool, origin, checkedAt, prov string) torznab.SearchResultItem {
		ra := model.NewGameReleaseAttributes(name, platform, parsers.GamePlatformLabel(platform), "USA", "", "", datVerified)
		if ra != nil {
			ra.OriginID = origin
			ra.OriginCheckedAt = checkedAt
			ra.OriginProvenance = prov
		}
		return torrentContentResultItemToTorznabResultItem(search.TorrentContentResultItem{
			TorrentContent: model.TorrentContent{
				InfoHash:          ih,
				ContentType:       model.NewNullContentType(model.ContentTypeGame),
				ReleaseAttributes: ra,
				PublishedAt:       time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
				Torrent:           model.Torrent{InfoHash: ih, Name: name, Size: 4_000_000_000},
				Content:           model.Content{Type: model.ContentTypeGame, Source: model.SourceIGDB, ID: "1", Title: name},
			},
		}, true)
	}

	attrsOf := func(it torznab.SearchResultItem) map[string][]string {
		m := map[string][]string{}
		for _, a := range it.TorznabAttrs {
			m[a.AttrName] = append(m[a.AttrName], a.AttrValue)
		}
		return m
	}

	// Switch uses 1000 + 1090 (Console/Other) + platform="Nintendo Switch", NEVER 1180.
	swAttrs := attrsOf(makeItem("Super Mario Odyssey.nsp", parsers.GamePlatformSwitch, false, "", "", ""))
	require.Contains(t, swAttrs[torznab.AttrCategory], "1000")
	require.Contains(t, swAttrs[torznab.AttrCategory], "1090")
	require.NotContains(t, swAttrs[torznab.AttrCategory], "1180")
	require.Equal(t, []string{"Nintendo Switch"}, swAttrs[torznab.AttrPlatform])
	require.Empty(t, swAttrs[torznab.AttrDATVerified], "unverified ROM must not emit datverified")

	// PS5 uses 1000 + 1090 (Console/Other) + platform="PlayStation 5", NEVER 1180.
	ps5Attrs := attrsOf(makeItem("Demon's Souls [PS5]", parsers.GamePlatformPS5, false, "", "", ""))
	require.Contains(t, ps5Attrs[torznab.AttrCategory], "1000")
	require.Contains(t, ps5Attrs[torznab.AttrCategory], "1090")
	require.NotContains(t, ps5Attrs[torznab.AttrCategory], "1180")
	require.Equal(t, []string{"PlayStation 5"}, ps5Attrs[torznab.AttrPlatform])

	// PS4 ONLY uses 1000 + 1180 + platform="PlayStation 4".
	ps4Attrs := attrsOf(makeItem("God of War [CUSA07408]", parsers.GamePlatformPS4, true, "", "", ""))
	require.Contains(t, ps4Attrs[torznab.AttrCategory], "1000")
	require.Contains(t, ps4Attrs[torznab.AttrCategory], "1180")
	require.Equal(t, []string{"PlayStation 4"}, ps4Attrs[torznab.AttrPlatform])
	require.Equal(t, []string{"true"}, ps4Attrs[torznab.AttrDATVerified])

	// PC game uses 4050 + 4000 + platform="PC" + provenance attrs (never Console 1000).
	pcAttrs := attrsOf(makeItem("Synthetic RPG [Repack]", parsers.GamePlatformPC, false, "origin.example.invalid", "2026-12-23T12:00:00Z", "Matches official post (origin.example.invalid, checked 2026-12-23)"))
	require.Contains(t, pcAttrs[torznab.AttrCategory], "4050")
	require.Contains(t, pcAttrs[torznab.AttrCategory], "4000")
	require.NotContains(t, pcAttrs[torznab.AttrCategory], "1000")
	require.Equal(t, []string{"PC"}, pcAttrs[torznab.AttrPlatform])
	require.Equal(t, []string{"origin.example.invalid"}, pcAttrs[torznab.AttrOrigin])
	require.Equal(t, []string{"Matches official post (origin.example.invalid, checked 2026-12-23)"}, pcAttrs[torznab.AttrProvenance])
}

func TestTorznabConsoleAndPCGamesBypassDHTMS(t *testing.T) {
	cfg := dhtms.DefaultConfig()
	cfg.Mode = dhtms.ReadModeServe
	cfg.Endpoint = "http://127.0.0.1:1"
	client, err := dhtms.NewClient(cfg)
	require.NoError(t, err)
	a := Adapter{dhtms: client}

	for _, cat := range []int{1000, 1010, 1090, 1110, 1180, 4000, 4050} {
		require.False(t, a.canServeFromDHTMS(torznab.SearchRequest{
			Type: torznab.FunctionSearch,
			Cats: []int{cat},
		}), "cat %d must bypass DH-TMS", cat)
	}
}
