package adapter

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/stretchr/testify/require"
)

func TestSanitizePublicMagnetTrackers(t *testing.T) {
	got := sanitizePublicMagnetTrackers([]string{
		" udp://tracker.opentrackr.org:1337/announce ",
		"udp://tracker.opentrackr.org:1337/announce", // duplicate
		"https://public.example.org/announce",
		(&url.URL{Scheme: "http", User: url.User("acct"), Host: "example.invalid", Path: "/announce"}).String(), // userinfo rejected
		"ftp://invalid.example.org/announce",                                                                    // scheme rejected
		"",
		"not-a-url",
	})
	require.Equal(t, []string{
		"udp://tracker.opentrackr.org:1337/announce",
		"https://public.example.org/announce",
	}, got)
}

func TestMagnetTrackersAppendedOnlyForVerifiedPublicTorrents(t *testing.T) {
	pubHash, _ := protocol.ParseInfoHash("1111111111111111111111111111111111111111")
	privHash, _ := protocol.ParseInfoHash("2222222222222222222222222222222222222222")
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	stub := stubRSSSearch{
		items: []search.TorrentContentResultItem{
			{
				TorrentContent: model.TorrentContent{
					InfoHash:    pubHash,
					PublishedAt: now,
					Torrent: model.Torrent{
						InfoHash: pubHash,
						Name:     "Public.Release.2026.1080p",
						Size:     1000,
						Private:  false,
					},
				},
			},
			{
				TorrentContent: model.TorrentContent{
					InfoHash:    privHash,
					PublishedAt: now.Add(-time.Minute),
					Torrent: model.Torrent{
						InfoHash: privHash,
						Name:     "Private.Release.2026.1080p",
						Size:     2000,
						Private:  true,
					},
				},
			},
		},
	}

	tr1 := "udp://tracker.opentrackr.org:1337/announce"
	tr2 := "udp://open.demonii.com:1337/announce"
	a := New(stub).WithMagnetTrackers([]string{tr1, tr2})
	prof := torznab.Profile{ID: "default", DefaultLimit: 100, MaxLimit: 100}

	res, err := a.Search(context.Background(), torznab.SearchRequest{
		Profile: prof,
		Type:    torznab.FunctionMovie,
	})
	require.NoError(t, err)
	require.Len(t, res.Channel.Items, 2)

	wantSuffix := "&tr=" + url.QueryEscape(tr1) + "&tr=" + url.QueryEscape(tr2)

	// Public item receives &tr= hints on both Enclosure.URL and AttrMagnetURL.
	pubItem := res.Channel.Items[0]
	require.Contains(t, pubItem.Enclosure.URL, wantSuffix)
	var pubAttr string
	for _, attr := range pubItem.TorznabAttrs {
		if attr.AttrName == torznab.AttrMagnetURL {
			pubAttr = attr.AttrValue
		}
	}
	require.Equal(t, pubItem.Enclosure.URL, pubAttr)

	// Private item MUST NEVER receive any &tr= public tracker hint.
	privItem := res.Channel.Items[1]
	require.NotContains(t, privItem.Enclosure.URL, "&tr=")
	for _, attr := range privItem.TorznabAttrs {
		if attr.AttrName == torznab.AttrMagnetURL {
			require.NotContains(t, attr.AttrValue, "&tr=")
		}
	}
}
