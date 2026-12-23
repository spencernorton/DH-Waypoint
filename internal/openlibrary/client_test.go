package openlibrary

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHTTPClientLookupByISBN(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/isbn/9780441172719.json":
			// Legitimate same-origin 302 redirect (as Open Library does /isbn/* -> /books/*).
			http.Redirect(w, r, "/books/OL123M.json", http.StatusFound)
		case "/books/OL123M.json":
			_, _ = w.Write([]byte(`{
				"title": "Dune",
				"publish_date": "1990",
				"isbn_13": ["978-0-441-17271-9"],
				"isbn_10": ["0-441-17271-7"],
				"works": [{"key": "/works/OL893415W"}],
				"languages": [{"key": "/languages/eng"}]
			}`))
		case "/works/OL893415W.json":
			_, _ = w.Write([]byte(`{
				"title": "Dune",
				"first_publish_date": "August 1965",
				"authors": [{"author": {"key": "/authors/OL79034A"}}],
				"subjects": ["Science fiction"]
			}`))
		case "/authors/OL79034A.json":
			_, _ = w.Write([]byte(`{"name": "Frank Herbert"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewHTTPClient(srv.URL, srv.Client())
	client.minGap = 0

	work, err := client.LookupByISBN(context.Background(), "978-0-441-17271-9")
	require.NoError(t, err)
	require.Equal(t, "OL893415W", work.ID)
	require.Equal(t, "Dune", work.Title)
	require.Equal(t, []string{"Frank Herbert"}, work.Authors)
	require.Equal(t, 1965, work.FirstPublishYear)
	require.Equal(t, []string{"9780441172719"}, work.ISBN13)
	require.Equal(t, []string{"0441172717"}, work.ISBN10)
	require.Equal(t, []string{"eng"}, work.Languages)

	_, err = client.LookupByISBN(context.Background(), "9780000000000")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestHTTPClientBlocksSSRFAuthorKeyAndCrossOriginRedirects(t *testing.T) {
	evilHit := false
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit = true
		_, _ = w.Write([]byte(`{"name": "Evil"}`))
	}))
	defer evilSrv.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/isbn/9780441172719.json":
			_, _ = w.Write([]byte(`{
				"title": "Dune",
				"works": [{"key": "/works/OL893415W"}]
			}`))
		case "/works/OL893415W.json":
			// Hostile author keys attempting userinfo SSRF & path traversal must be ignored.
			_, _ = w.Write([]byte(`{
				"title": "Dune",
				"authors": [
					{"author": {"key": "@evil.example.invalid/internal/meta-data/#"}},
					{"author": {"key": "/authors/../secret"}}
				]
			}`))
		case "/isbn/9780593099322.json":
			http.Redirect(w, r, evilSrv.URL+"/steal", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewHTTPClient(srv.URL, srv.Client())
	client.minGap = 0

	work, err := client.LookupByISBN(context.Background(), "9780441172719")
	require.NoError(t, err)
	require.Equal(t, "OL893415W", work.ID)
	require.Empty(t, work.Authors, "malicious author keys must be dropped")
	require.False(t, evilHit)

	// Cross-origin redirect must fail closed.
	_, err = client.LookupByISBN(context.Background(), "9780593099322")
	require.Error(t, err)
	require.Contains(t, err.Error(), "cross-origin")
	require.False(t, evilHit)

	// Invalid base URL fails closed on lookup.
	bad := NewHTTPClient("ftp://evil.invalid", nil)
	_, err = bad.LookupByISBN(context.Background(), "9780441172719")
	require.Error(t, err)
}

func TestHTTPClientSerializedRateLimitSlots(t *testing.T) {
	var mu sync.Mutex
	var times []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		mu.Unlock()
		_, _ = w.Write([]byte(`{"docs":[]}`))
	}))
	defer srv.Close()

	client := NewHTTPClient(srv.URL, srv.Client())
	client.minGap = 25 * time.Millisecond

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.Search(context.Background(), "Dune", "", 0)
			require.NoError(t, err)
		}()
	}
	wg.Wait()

	require.Len(t, times, 4)
	totalSpan := times[len(times)-1].Sub(times[0])
	require.GreaterOrEqual(t, totalSpan, 60*time.Millisecond, "concurrent workers must serialize across minGap slots")
}

func TestHTTPClientSearchSanitizesHyphenatedISBNsAndBounds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search.json":
			if r.URL.Query().Get("title") == "oversized" {
				_, _ = w.Write([]byte(strings.Repeat("a", maxResponseBytes+16)))
				return
			}
			require.Equal(t, "Dune", r.URL.Query().Get("title"))
			require.Equal(t, "Frank Herbert", r.URL.Query().Get("author"))
			_, _ = w.Write([]byte(`{
				"docs": [{
					"key": "/works/OL893415W",
					"title": "Dune",
					"author_name": ["Frank Herbert"],
					"first_publish_year": 1965,
					"isbn": ["0-441-17271-7", "978-0-441-17271-0", "978-0-441-17271-9", "invalid-12345"],
					"language": ["eng"],
					"edition_count": 120
				}]
			}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client := NewHTTPClient(srv.URL, srv.Client())
	client.minGap = 0

	works, err := client.Search(context.Background(), "Dune", "Frank Herbert", 1965)
	require.NoError(t, err)
	require.Len(t, works, 1)
	require.Equal(t, "OL893415W", works[0].ID)
	require.Equal(t, 120, works[0].EditionCount)
	require.Equal(t, []string{"9780441172719"}, works[0].ISBN13)
	require.Equal(t, []string{"0441172717"}, works[0].ISBN10)

	_, err = client.Search(context.Background(), "oversized", "", 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds 1 MiB")
}
