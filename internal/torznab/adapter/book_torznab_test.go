package adapter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/spencernorton/DH-Waypoint/internal/torznab/httpserver"
	"github.com/stretchr/testify/require"
)

func TestTorznabBookCapsAndISBNRefs(t *testing.T) {
	caps := torznab.ProfileDefault.Caps()
	require.Contains(t, caps.Searching.BookSearch.SupportedParams, "author,title,year")
	require.Contains(t, caps.Searching.BookSearch.SupportedParams, "isbn")

	// ISBN-10 normalizes to canonical ISBN-13 plus ISBN-10 fallback.
	refs := requestIdentifierRefs(torznab.SearchRequest{
		Type: torznab.FunctionBook,
		ISBN: model.NewNullString("0-441-17271-7"),
	})
	require.Equal(t, []model.ContentRef{
		{Type: model.ContentTypeEbook, Source: model.SourceISBN, ID: "9780441172719"},
		{Type: model.ContentTypeEbook, Source: model.SourceISBN, ID: "0441172717"},
	}, refs)

	// Invalid-checksum ISBN still emits cleaned ref so query returns 0 matches cleanly.
	rawRefs := requestIdentifierRefs(torznab.SearchRequest{
		Type: torznab.FunctionBook,
		ISBN: model.NewNullString("978-0-441-17271-0"),
	})
	require.Equal(t, []model.ContentRef{
		{Type: model.ContentTypeEbook, Source: model.SourceISBN, ID: "9780441172710"},
	}, rawRefs)

	// Punctuation-only ISBN ("---") must still emit a ref instead of degrading to unfiltered browse.
	dashRefs := requestIdentifierRefs(torznab.SearchRequest{
		Type: torznab.FunctionBook,
		ISBN: model.NewNullString("---"),
	})
	require.Equal(t, []model.ContentRef{
		{Type: model.ContentTypeEbook, Source: model.SourceISBN, ID: "---"},
	}, dashRefs)
}

func TestTorznabBookQueriesBypassDHTMS(t *testing.T) {
	cfg := dhtms.DefaultConfig()
	cfg.Mode = dhtms.ReadModeServe
	cfg.Endpoint = "http://127.0.0.1:1"
	client, err := dhtms.NewClient(cfg)
	require.NoError(t, err)
	a := Adapter{dhtms: client}

	for _, tc := range []struct {
		name string
		req  torznab.SearchRequest
	}{
		{"t=book", torznab.SearchRequest{Type: torznab.FunctionBook}},
		{"isbn param", torznab.SearchRequest{Type: torznab.FunctionSearch, ISBN: model.NewNullString("9780441172719")}},
		{"cat 7000", torznab.SearchRequest{Type: torznab.FunctionSearch, Cats: []int{7000}}},
		{"cat 7020", torznab.SearchRequest{Type: torznab.FunctionSearch, Cats: []int{7020}}},
		{"cat 7030", torznab.SearchRequest{Type: torznab.FunctionSearch, Cats: []int{7030}}},
		{"search with author", torznab.SearchRequest{Type: torznab.FunctionSearch, Author: "Frank Herbert"}},
		{"search with title", torznab.SearchRequest{Type: torznab.FunctionSearch, Title: "Dune"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, a.canServeFromDHTMS(tc.req))
		})
	}

	// Ordinary movie/TV requests still use DH-TMS.
	require.True(t, a.canServeFromDHTMS(torznab.SearchRequest{Type: torznab.FunctionMovie, Query: "Dune"}))
	require.True(t, a.canServeFromDHTMS(torznab.SearchRequest{Type: torznab.FunctionTV, Cats: []int{5040}}))
}

func TestTorznabEbookResultEmitsBookAttributesAndSubcategory(t *testing.T) {
	ih := protocol.MustParseInfoHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	item := search.TorrentContentResultItem{
		TorrentContent: model.TorrentContent{
			InfoHash:    ih,
			ContentType: model.NewNullContentType(model.ContentTypeEbook),
			PublishedAt: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC),
			Torrent: model.Torrent{
				InfoHash: ih,
				Name:     "Frank Herbert - Dune (1965) [EPUB]",
				Size:     2_500_000,
			},
			Content: model.Content{
				Type:        model.ContentTypeEbook,
				Source:      model.SourceOpenLibrary,
				ID:          "OL893415W",
				Title:       "Dune",
				ReleaseYear: 1965,
				Attributes: []model.ContentAttribute{
					{Source: model.SourceOpenLibrary, Key: "author", Value: "Frank Herbert"},
					{Source: model.SourceISBN, Key: "id", Value: "9780441172719"},
				},
			},
		},
	}

	out := torrentContentResultItemToTorznabResultItem(item, true)
	attrMap := map[string][]string{}
	for _, a := range out.TorznabAttrs {
		attrMap[a.AttrName] = append(attrMap[a.AttrName], a.AttrValue)
	}
	require.Contains(t, attrMap[torznab.AttrCategory], "7000")
	require.Contains(t, attrMap[torznab.AttrCategory], "7020")
	require.Equal(t, []string{"Frank Herbert"}, attrMap[torznab.AttrAuthor])
	require.Equal(t, []string{"Dune"}, attrMap[torznab.AttrBookTitle])
	require.Equal(t, []string{"9780441172719"}, attrMap[torznab.AttrISBN])
	require.Equal(t, []string{"1965"}, attrMap[torznab.AttrYear])
}

type captureBookClient struct {
	got torznab.SearchRequest
}

func (c *captureBookClient) Search(_ context.Context, req torznab.SearchRequest) (torznab.SearchResult, error) {
	c.got = req
	return torznab.SearchResult{}, nil
}

func TestTorznabHTTPHandlerParsesBookISBN(t *testing.T) {
	gin.SetMode(gin.TestMode)
	capClient := &captureBookClient{}
	builder := httpserver.New(lazy.New(func() (torznab.Client, error) { return capClient, nil }), torznab.NewDefaultConfig(), nil)
	engine := gin.New()
	require.NoError(t, builder.Apply(engine))

	req := httptest.NewRequest(http.MethodGet, "/torznab/?t=book&author=Frank+Herbert&title=Dune&isbn=978-0-441-17271-9&cat=7020", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, torznab.FunctionBook, capClient.got.Type)
	require.Equal(t, "Frank Herbert", capClient.got.Author)
	require.Equal(t, "Dune", capClient.got.Title)
	require.True(t, capClient.got.ISBN.Valid)
	require.Equal(t, "978-0-441-17271-9", capClient.got.ISBN.String)
	require.Equal(t, []int{7020}, capClient.got.Cats)
}
