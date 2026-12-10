package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/leanmode"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/stretchr/testify/require"
)

type spyReversingReranker struct {
	calls int
}

func (s *spyReversingReranker) Rerank(_ context.Context, items []search.TorrentContentResultItem) []search.TorrentContentResultItem {
	s.calls++
	out := make([]search.TorrentContentResultItem, len(items))
	for i := range items {
		out[i] = items[len(items)-1-i]
	}
	return out
}

type stubRSSSearch struct {
	search.Search
	items []search.TorrentContentResultItem
}

func (s stubRSSSearch) TorrentContent(_ context.Context, _ ...query.Option) (search.TorrentContentResult, error) {
	return search.TorrentContentResult{Items: append([]search.TorrentContentResultItem(nil), s.items...)}, nil
}

func TestIsChronologicalRSSClassification(t *testing.T) {
	require.True(t, isChronologicalRSS(torznab.SearchRequest{Type: torznab.FunctionSearch}, nil))
	require.True(t, isChronologicalRSS(torznab.SearchRequest{Type: torznab.FunctionMovie, Cats: []int{2000}}, nil))
	require.True(t, isChronologicalRSS(torznab.SearchRequest{Type: torznab.FunctionTV, Cats: []int{5000}}, nil))

	require.False(t, isChronologicalRSS(torznab.SearchRequest{Type: torznab.FunctionMovie, Query: "Synthetic"}, nil))
	require.False(t, isChronologicalRSS(torznab.SearchRequest{Type: torznab.FunctionTV, Season: model.NewNullInt(1)}, nil))
	require.False(t, isChronologicalRSS(torznab.SearchRequest{Type: torznab.FunctionTV, AirDate: model.Date{Year: 2026, Month: 12, Day: 1}}, nil))
	require.False(t, isChronologicalRSS(torznab.SearchRequest{Type: torznab.FunctionMovie}, []model.ContentRef{{Type: model.ContentTypeMovie, Source: "imdb", ID: "tt0000001"}}))
}

func TestPostgresRSSSkipsRerankerPreservingChronologicalOrder(t *testing.T) {
	t1 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)
	ih1, _ := protocol.ParseInfoHash("1111111111111111111111111111111111111111")
	ih2, _ := protocol.ParseInfoHash("2222222222222222222222222222222222222222")
	stub := stubRSSSearch{
		items: []search.TorrentContentResultItem{
			{TorrentContent: model.TorrentContent{InfoHash: ih1, PublishedAt: t1, Torrent: model.Torrent{InfoHash: ih1, Name: "Newest.2026.1080p"}}},
			{TorrentContent: model.TorrentContent{InfoHash: ih2, PublishedAt: t2, Torrent: model.Torrent{InfoHash: ih2, Name: "Older.2026.1080p"}}},
		},
	}
	rr := &spyReversingReranker{}
	a := NewWithFiltersAndRanker(stub, nil, false, nil, FreshnessConfig{}, rr)
	prof := torznab.Profile{ID: "default", DefaultLimit: 100, MaxLimit: 100}

	// Empty-query RSS must skip reranker and keep Newest first.
	rssRes, err := a.Search(context.Background(), torznab.SearchRequest{Profile: prof, Type: torznab.FunctionMovie, Cats: []int{2000}})
	require.NoError(t, err)
	require.Equal(t, 0, rr.calls)
	require.Len(t, rssRes.Channel.Items, 2)
	require.Equal(t, "Newest.2026.1080p", rssRes.Channel.Items[0].Title)

	// Text search must still invoke reranker.
	txtRes, err := a.Search(context.Background(), torznab.SearchRequest{Profile: prof, Type: torznab.FunctionMovie, Query: "Synthetic"})
	require.NoError(t, err)
	require.Equal(t, 1, rr.calls)
	require.Len(t, txtRes.Channel.Items, 2)
	require.Equal(t, "Older.2026.1080p", txtRes.Channel.Items[0].Title)
}

func TestDHTMSRSSSkipsRerankerAndDelegatesOffset(t *testing.T) {
	var observedOffset int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/rss":
			var req dhtms.RSSRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			observedOffset = req.Offset
			_ = json.NewEncoder(w).Encode(dhtms.RSSResponse{
				Docs: []dhtms.DocHit{
					{InfoHashV1: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "First.Newest.2026.1080p", ContentType: dhtms.ContentTypeToCode("movie"), PublishedEpoch: 1796860000, CreatedEpoch: 1796860000, SizeBytes: 1000},
					{InfoHashV1: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Name: "Second.Older.2026.1080p", ContentType: dhtms.ContentTypeToCode("movie"), PublishedEpoch: 1796850000, CreatedEpoch: 1796850000, SizeBytes: 1000},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, err := dhtms.NewClient(dhtms.Config{
		Mode:     dhtms.ReadModeServe,
		Endpoint: srv.URL,
		Timeout:  2 * time.Second,
	})
	require.NoError(t, err)
	defer cli.Close()

	rr := &spyReversingReranker{}
	a := NewWithFiltersAndRanker(stubRSSSearch{}, nil, false, nil, FreshnessConfig{}, rr).
		WithDHTMS(cli, nil, dhtms.NewMetrics(), leanmode.NewStore(nil))
	prof := torznab.Profile{ID: "default", DefaultLimit: 100, MaxLimit: 100}

	res, err := a.Search(context.Background(), torznab.SearchRequest{
		Profile: prof,
		Type:    torznab.FunctionMovie,
		Cats:    []int{2000},
		Offset:  model.NewNullUint(100),
	})
	require.NoError(t, err)
	require.Equal(t, 0, rr.calls, "chronological RSS must not call priors reranker")
	require.Equal(t, 100, observedOffset, "chronological RSS with reranker configured should still delegate offset")
	require.Len(t, res.Channel.Items, 2)
	require.Equal(t, "First.Newest.2026.1080p", res.Channel.Items[0].Title)
}
