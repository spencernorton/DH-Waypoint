package adapter

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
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

type spyPGSearch struct {
	search.Search
	calls atomic.Int32
	items []search.TorrentContentResultItem
}

func (s *spyPGSearch) TorrentContent(_ context.Context, _ ...query.Option) (search.TorrentContentResult, error) {
	s.calls.Add(1)
	return search.TorrentContentResult{Items: s.items}, nil
}

func TestTorznabDirectServeAndFailClosedPGFallback(t *testing.T) {
	var expired, linkedOnly atomic.Bool
	t.Setenv("ADMISSION_MODE", "legacy")
	pubHash := strings.Repeat("a1", 20)
	unlinkedHash := strings.Repeat("a2", 20)
	pgHash := strings.Repeat("b1", 20)
	seeders := uint32(33)
	leechers := uint32(5)
	nowEpoch := uint32(time.Now().Unix())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if expired.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"governance_lease_expired","code":"lease_expired"}`))
			return
		}
		switch r.URL.Path {
		case "/v1/search":
			_ = json.NewEncoder(w).Encode(dhtms.SearchResponse{
				Docs: []dhtms.DocHit{{
					DocID: 1, InfoHashV1: pubHash, Name: "The.Usual.Suspects.1995.1080p.BluRay",
					SizeBytes: 8_000_000_000, ContentType: 1, Resolution: 6, Year: 1995,
					PublishedEpoch: nowEpoch, CreatedEpoch: nowEpoch, Seeders: &seeders, Leechers: &leechers,
				}},
			})
		case "/v1/lookup":
			var req dhtms.LookupRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			linkedOnly.Store(req.LinkedOnly)
			_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{
				Linked: []dhtms.DocHit{{
					DocID: 1, InfoHashV1: pubHash, Name: "The.Usual.Suspects.1995.1080p.BluRay",
					SizeBytes: 8_000_000_000, ContentType: 1, Resolution: 6, Year: 1995,
					PublishedEpoch: nowEpoch, CreatedEpoch: nowEpoch, Seeders: &seeders, Leechers: &leechers,
				}},
				Unlinked: []dhtms.DocHit{{
					DocID: 2, InfoHashV1: unlinkedHash, Name: "The.Usual.Suspects.1995.720p.WEBRip",
					SizeBytes: 3_000_000_000, ContentType: 0, Resolution: 5, Year: 1995,
					PublishedEpoch: nowEpoch, CreatedEpoch: nowEpoch,
				}},
			})
		case "/v1/rss":
			_ = json.NewEncoder(w).Encode(dhtms.RSSResponse{
				Docs: []dhtms.DocHit{{
					DocID: 1, InfoHashV1: pubHash, Name: "The.Usual.Suspects.1995.1080p.BluRay",
					SizeBytes: 8_000_000_000, ContentType: 1, Resolution: 6,
					PublishedEpoch: nowEpoch, CreatedEpoch: nowEpoch,
				}},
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

	pgIH, err := protocol.ParseInfoHash(pgHash)
	require.NoError(t, err)
	spy := &spyPGSearch{
		items: []search.TorrentContentResultItem{{
			TorrentContent: model.TorrentContent{
				InfoHash:    pgIH,
				ContentType: model.NewNullContentType(model.ContentTypeMovie),
				PublishedAt: time.Now().UTC(),
				Size:        1000,
				Torrent: model.Torrent{
					InfoHash: pgIH,
					Name:     "PG.Fallback.Movie.2026.1080p",
					Size:     1000,
				},
			},
		}},
	}

	lean := leanmode.NewStore(nil)
	metrics := dhtms.NewMetrics()
	adp := New(spy).WithDHTMS(cli, nil, metrics, lean)

	// 1. Text search serves directly from DH-TMS (0 PG queries).
	res, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type:  torznab.FunctionSearch,
		Query: "usual suspects",
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load(), "direct DH-TMS serve must not query PG")
	require.Len(t, res.Channel.Items, 1)
	require.Equal(t, "The.Usual.Suspects.1995.1080p.BluRay", res.Channel.Items[0].Title)

	// 2. IMDB lookup returns linked + unlinked fallback directly from DH-TMS (0 PG queries).
	luRes, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type:   torznab.FunctionMovie,
		IMDBID: model.NewNullString("tt0114814"),
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load())
	require.Len(t, luRes.Channel.Items, 2)
	require.False(t, linkedOnly.Load())
	t.Run("mapped only with a legacy daemon", func(t *testing.T) {
		t.Setenv("ADMISSION_MODE", "mapped_only")
		got, err := adp.Search(t.Context(), torznab.SearchRequest{Type: torznab.FunctionMovie, IMDBID: model.NewNullString("tt0114814")})
		require.NoError(t, err)
		require.True(t, linkedOnly.Load())
		require.Len(t, got.Channel.Items, 1)
		require.Equal(t, luRes.Channel.Items[0].Title, got.Channel.Items[0].Title)
		require.Zero(t, spy.calls.Load())
	})

	// 3. RSS browse serves directly from DH-TMS (0 PG queries).
	rssRes, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type: torznab.FunctionMovie,
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load())
	require.Len(t, rssRes.Channel.Items, 1)

	// 4. Fail-closed lease expiry (503) transparently falls back to PostgreSQL!
	expired.Store(true)
	fbRes, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type:  torznab.FunctionSearch,
		Query: "fallback",
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), spy.calls.Load(), "lease expiry must fall back to PG")
	require.Len(t, fbRes.Channel.Items, 1)
	require.Equal(t, "PG.Fallback.Movie.2026.1080p", fbRes.Channel.Items[0].Title)

	// 5. Global LEAN MODE bypasses DH-TMS and queries PostgreSQL directly.
	expired.Store(false)
	lean.SetActiveProfile(&leanmode.ProfileConfig{ID: "p1", Mode: leanmode.ModeServe}, true)
	leanRes, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type:  torznab.FunctionSearch,
		Query: "usual suspects",
	})
	require.NoError(t, err)
	require.Equal(t, int32(2), spy.calls.Load(), "global LEAN MODE must bypass DH-TMS")
	require.Len(t, leanRes.Channel.Items, 1)
	require.Equal(t, "PG.Fallback.Movie.2026.1080p", leanRes.Channel.Items[0].Title)
}

func TestTorznabDHTMSServesProwlarrMultiCatAnd3DAnime(t *testing.T) {
	movie3DHash := strings.Repeat("11", 20)
	animeTVHash := strings.Repeat("22", 20)
	plainTVHash := strings.Repeat("33", 20)
	nowEpoch := uint32(time.Now().Unix())

	var lastRSSReq dhtms.RSSRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		require.Equal(t, "/v1/rss", r.URL.Path)
		lastRSSReq = dhtms.RSSRequest{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&lastRSSReq))
		docs := []dhtms.DocHit{
			{
				DocID: 1, InfoHashV1: movie3DHash, Name: "Avatar.2009.1080p.3D.SBS.BluRay",
				SizeBytes: 12_000_000_000, ContentType: 1, Resolution: 6, Video3D: 2, VideoSource: 9, VideoCodec: 3,
				PublishedEpoch: nowEpoch, CreatedEpoch: nowEpoch,
			},
			{
				DocID: 2, InfoHashV1: animeTVHash, Name: "[SubsPlease] Frieren - 01 (1080p)",
				SizeBytes: 1_500_000_000, ContentType: 2, Resolution: 6, IsAnime: true, VideoSource: 7, VideoCodec: 8,
				PublishedEpoch: nowEpoch - 10, CreatedEpoch: nowEpoch - 10,
			},
			{
				DocID: 3, InfoHashV1: plainTVHash, Name: "Ordinary.Show.S01E01.720p.WEBRip",
				SizeBytes: 900_000_000, ContentType: 2, Resolution: 5, IsAnime: false, VideoSource: 8, VideoCodec: 1,
				PublishedEpoch: nowEpoch - 20, CreatedEpoch: nowEpoch - 20,
			},
		}
		_ = json.NewEncoder(w).Encode(dhtms.RSSResponse{Docs: docs})
	}))
	defer srv.Close()

	cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
	require.NoError(t, err)
	defer cli.Close()

	spy := &spyPGSearch{}
	adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

	// 1. Prowlarr default Movies poll (2000,2040,2060) collapses to pure ct=1 with 0 PG queries!
	resMovies, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type: torznab.FunctionMovie,
		Cats: []int{2000, 2040, 2060},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load())
	require.NotNil(t, lastRSSReq.ContentType)
	require.Equal(t, uint8(1), *lastRSSReq.ContentType)
	require.Empty(t, lastRSSReq.AnyClauses)
	require.Len(t, resMovies.Channel.Items, 1)

	// 2. Prowlarr default TV poll (5000,5040,5070) collapses to pure ct=2 with 0 PG queries!
	resTV, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type: torznab.FunctionTV,
		Cats: []int{5000, 5040, 5070},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load())
	require.NotNil(t, lastRSSReq.ContentType)
	require.Equal(t, uint8(2), *lastRSSReq.ContentType)
	require.Empty(t, lastRSSReq.AnyClauses)
	require.Len(t, resTV.Channel.Items, 2)

	// 3. Dedicated cat=2060 (Movies/3D) sends require_3d clause and serves directly from DH-TMS!
	res3D, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type: torznab.FunctionSearch,
		Cats: []int{2060},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load())
	require.Len(t, lastRSSReq.AnyClauses, 1)
	require.True(t, lastRSSReq.AnyClauses[0].Require3D)
	require.Len(t, res3D.Channel.Items, 1)
	require.Equal(t, movie3DHash, res3D.Channel.Items[0].GUID)

	// 4. Dedicated cat=5070 (TV/Anime) sends require_anime clause, filters non-anime, and emits 5070 attr!
	resAnime, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type: torznab.FunctionSearch,
		Cats: []int{5070},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load())
	require.Len(t, lastRSSReq.AnyClauses, 1)
	require.True(t, lastRSSReq.AnyClauses[0].RequireAnime)
	require.Len(t, resAnime.Channel.Items, 1)
	require.Equal(t, animeTVHash, resAnime.Channel.Items[0].GUID)
	has5070 := false
	for _, a := range resAnime.Channel.Items[0].TorznabAttrs {
		if a.AttrName == torznab.AttrCategory && a.AttrValue == "5070" {
			has5070 = true
		}
	}
	require.True(t, has5070, "anime TV hit from DH-TMS must emit category 5070 attr")

	// 5. Mixed known + unknown category (2000,9999) ignores unknown cat 9999 instead of widening to all types.
	resMixed, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type: torznab.FunctionSearch,
		Cats: []int{2000, 9999},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load())
	require.NotNil(t, lastRSSReq.ContentType)
	require.Equal(t, uint8(1), *lastRSSReq.ContentType)
	require.True(t, lastRSSReq.RequireV1)
	require.Len(t, resMixed.Channel.Items, 1)
	require.Equal(t, movie3DHash, resMixed.Channel.Items[0].GUID)

	// 6. Unknown-only category (9999) stays unconstrained across all types (matches PG).
	resUnknownOnly, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type: torznab.FunctionSearch,
		Cats: []int{9999},
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load())
	require.Nil(t, lastRSSReq.ContentType)
	require.Empty(t, lastRSSReq.AnyClauses)
	require.Len(t, resUnknownOnly.Channel.Items, 3)

	// 7. Deep search window (limit + offset + 1 > 500) bypasses DH-TMS to PG instead of truncating.
	_, err = adp.Search(context.Background(), torznab.SearchRequest{
		Profile: torznab.Profile{DefaultLimit: 50, MaxLimit: 100},
		Type:    torznab.FunctionSearch,
		Query:   "avatar",
		Limit:   model.NewNullUint(100),
		Offset:  model.NewNullUint(450),
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), spy.calls.Load(), "deep search offset > 500 must bypass DH-TMS to PG")
}

func TestTorznabDHTMSUnknownEntityBypassesToPG(t *testing.T) {
	var lastLookupReq dhtms.LookupRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		require.Equal(t, "/v1/lookup", r.URL.Path)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&lastLookupReq))
		_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{EntityFound: false})
	}))
	defer srv.Close()

	cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
	require.NoError(t, err)
	defer cli.Close()

	spy := &spyPGSearch{}
	adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)
	_, err = adp.Search(context.Background(), torznab.SearchRequest{
		Type:   torznab.FunctionMovie,
		IMDBID: model.NewNullString("tt9999999"),
	})
	require.NoError(t, err)
	require.True(t, lastLookupReq.RequireV1)
	require.Equal(t, int32(1), spy.calls.Load(), "unknown entity_found=false must bypass to PG")
}

func TestTorznabDHTMSHydratesAllAttrsAndPreservesNonAuthoritativeZeroSeeders(t *testing.T) {
	freshDHTHash := strings.Repeat("d1", 20)
	deadTrackerHash := strings.Repeat("d2", 20)
	liveTrackerHash := strings.Repeat("d3", 20)
	now := time.Now().UTC().Truncate(time.Second)
	nowEpoch := uint32(now.Unix())
	checkedEpoch := uint32(now.Add(-10 * time.Minute).Unix())
	zero := uint32(0)
	twelve := uint32(12)
	three := uint32(3)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		require.Equal(t, "/v1/lookup", r.URL.Path)
		_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{
			EntityFound: true,
			Linked: []dhtms.DocHit{
				{
					DocID:                1,
					InfoHashV1:           freshDHTHash,
					Name:                 "Severance.S02E04.1080p.WEB-DL.H265-FLUX",
					SizeBytes:            2_500_000_000,
					ContentType:          2,
					Resolution:           6,
					EntityID:             42,
					ContentSource:        "tmdb",
					ContentID:            "95479",
					ContentTitle:         "Severance",
					AltIdentifiers:       []dhtms.AltIdentifier{{Source: "tvdb", ID: "371980"}, {Source: "imdb", ID: "tt11280740"}},
					Year:                 2022,
					PublishedEpoch:       nowEpoch,
					CreatedEpoch:         nowEpoch,
					EpisodesJson:         `{"2":{"4":{}}}`,
					ReleaseGroup:         "FLUX",
					Seeders:              &zero,
					Leechers:             &three,
					SeedersAuthoritative: false,
					TrackerCheckedAt:     0,
				},
				{
					DocID:                2,
					InfoHashV1:           deadTrackerHash,
					Name:                 "Severance.S02E04.720p.WEB-DL-DEAD",
					SizeBytes:            1_200_000_000,
					ContentType:          2,
					Resolution:           5,
					EntityID:             42,
					ContentSource:        "tmdb",
					ContentID:            "95479",
					ContentTitle:         "Severance",
					AltIdentifiers:       []dhtms.AltIdentifier{{Source: "tvdb", ID: "371980"}, {Source: "imdb", ID: "tt11280740"}},
					Year:                 2022,
					PublishedEpoch:       nowEpoch,
					CreatedEpoch:         nowEpoch,
					EpisodesJson:         `{"2":{"4":{}}}`,
					ReleaseGroup:         "DEAD",
					Seeders:              &zero,
					Leechers:             &zero,
					SeedersAuthoritative: true,
					TrackerCheckedAt:     checkedEpoch,
				},
				{
					DocID:                3,
					InfoHashV1:           liveTrackerHash,
					Name:                 "Severance.S02E04.2160p.WEB-DL-NTb",
					SizeBytes:            6_000_000_000,
					ContentType:          2,
					Resolution:           7,
					EntityID:             42,
					ContentSource:        "tmdb",
					ContentID:            "95479",
					ContentTitle:         "Severance",
					AltIdentifiers:       []dhtms.AltIdentifier{{Source: "tvdb", ID: "371980"}, {Source: "imdb", ID: "tt11280740"}},
					Year:                 2022,
					PublishedEpoch:       nowEpoch,
					CreatedEpoch:         nowEpoch,
					EpisodesJson:         `{"2":{"4":{}}}`,
					ReleaseGroup:         "NTb",
					Seeders:              &twelve,
					Leechers:             &three,
					SeedersAuthoritative: true,
					TrackerCheckedAt:     checkedEpoch,
				},
			},
		})
	}))
	defer srv.Close()

	cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
	require.NoError(t, err)
	defer cli.Close()

	spy := &spyPGSearch{}
	adp := NewWithFilters(spy, nil, false, nil, FreshnessConfig{
		HideZeroSeeders:           true,
		AuthoritativeZeroOnly:     true,
		HideUnknownSeedersAgeDays: 14,
	}).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

	res, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type:   torznab.FunctionTV,
		TMDBID: model.NewNullString("95479"),
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load())

	// Dead authoritative tracker-zero torrent is dropped; fresh non-authoritative DHT bloom-zero
	// and live authoritative tracker torrent are BOTH preserved!
	require.Len(t, res.Channel.Items, 2)
	require.Equal(t, freshDHTHash, res.Channel.Items[0].GUID)
	require.Equal(t, liveTrackerHash, res.Channel.Items[1].GUID)

	extractAttrs := func(item torznab.SearchResultItem) map[string]string {
		raw, err := xml.Marshal(item)
		require.NoError(t, err)
		attrs := map[string]string{}
		dec := xml.NewDecoder(strings.NewReader(string(raw)))
		for {
			tok, e := dec.Token()
			if e != nil {
				break
			}
			if start, ok := tok.(xml.StartElement); ok && strings.HasSuffix(start.Name.Local, "attr") {
				var k, v string
				for _, a := range start.Attr {
					switch a.Name.Local {
					case "name":
						k = a.Value
					case "value":
						v = a.Value
					}
				}
				attrs[k] = v
			}
		}
		return attrs
	}

	dhtAttrs := extractAttrs(res.Channel.Items[0])
	require.Equal(t, "95479", dhtAttrs["tmdbid"])
	require.Equal(t, "371980", dhtAttrs["tvdbid"])
	require.Equal(t, "11280740", dhtAttrs["imdb"])
	require.Equal(t, "2022", dhtAttrs["year"])
	require.Equal(t, "2", dhtAttrs["season"])
	require.Equal(t, "4", dhtAttrs["episode"])
	require.Equal(t, "FLUX", dhtAttrs["team"])
	require.Equal(t, "0", dhtAttrs["downloadvolumefactor"])
	require.NotContains(t, dhtAttrs, "seeders", "non-authoritative bloom-zero must omit seeders attr")
	require.NotContains(t, dhtAttrs, "seedscheckedat", "non-authoritative hit must not emit seedscheckedat")

	trkAttrs := extractAttrs(res.Channel.Items[1])
	require.Equal(t, "12", trkAttrs["seeders"])
	require.Equal(t, time.Unix(int64(checkedEpoch), 0).UTC().Format(time.RFC3339), trkAttrs["seedscheckedat"])
	require.Equal(t, "NTb", trkAttrs["team"])
}

func TestTorznabDHTMSMultiIDAccumulatesWhenSiblingIDUnmapped(t *testing.T) {
	hit1Hash := strings.Repeat("e1", 20)
	hit2Hash := strings.Repeat("e2", 20)
	nowEpoch := uint32(time.Now().Unix())
	var allMissing atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		require.Equal(t, "/v1/lookup", r.URL.Path)
		var req dhtms.LookupRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if allMissing.Load() {
			_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{EntityFound: false})
			return
		}
		switch req.ContentSource {
		case "tvdb":
			// Unmapped sibling ID must NOT cause earlier/later valid matches to be discarded!
			_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{EntityFound: false})
		case "imdb":
			_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{
				EntityFound: true,
				Linked: []dhtms.DocHit{{
					DocID: 1, InfoHashV1: hit1Hash, Name: "Severance.S02E01.1080p.WEB-DL",
					ContentType: 2, PublishedEpoch: nowEpoch, CreatedEpoch: nowEpoch,
				}},
				// hit2 appears unlinked here and linked under tmdb — must be deduplicated cleanly.
				Unlinked: []dhtms.DocHit{{
					DocID: 2, InfoHashV1: hit2Hash, Name: "Severance.S02E02.1080p.WEB-DL",
					ContentType: 2, PublishedEpoch: nowEpoch - 10, CreatedEpoch: nowEpoch - 10,
				}},
			})
		case "tmdb":
			_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{
				EntityFound: true,
				Linked: []dhtms.DocHit{
					{
						DocID: 1, InfoHashV1: hit1Hash, Name: "Severance.S02E01.1080p.WEB-DL",
						ContentType: 2, PublishedEpoch: nowEpoch, CreatedEpoch: nowEpoch,
					},
					{
						DocID: 2, InfoHashV1: hit2Hash, Name: "Severance.S02E02.1080p.WEB-DL",
						ContentType: 2, PublishedEpoch: nowEpoch - 10, CreatedEpoch: nowEpoch - 10,
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{EntityFound: false})
		}
	}))
	defer srv.Close()

	cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
	require.NoError(t, err)
	defer cli.Close()

	spy := &spyPGSearch{}
	adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

	res, err := adp.Search(context.Background(), torznab.SearchRequest{
		Type:   torznab.FunctionTV,
		TVDBID: model.NewNullString("999999"),
		IMDBID: model.NewNullString("tt11280740"),
		TMDBID: model.NewNullString("95479"),
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), spy.calls.Load(), "valid imdb/tmdb matches must not fall back to PG just because tvdbid was unmapped")
	require.Len(t, res.Channel.Items, 2)
	require.Equal(t, hit1Hash, res.Channel.Items[0].GUID)
	require.Equal(t, hit2Hash, res.Channel.Items[1].GUID)

	// When ZERO supplied identifiers match in DH-TMS, still bypass to PG.
	allMissing.Store(true)
	_, err = adp.Search(context.Background(), torznab.SearchRequest{
		Type:   torznab.FunctionTV,
		TVDBID: model.NewNullString("999999"),
		IMDBID: model.NewNullString("tt9999999"),
		TMDBID: model.NewNullString("999999"),
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), spy.calls.Load(), "zero matched identifiers must bypass to PG")
}

type spyDemandRecorder struct {
	recorded [][]byte
}

func (s *spyDemandRecorder) RecordSearchDemand(hashes [][]byte) {
	for _, h := range hashes {
		cp := append([]byte(nil), h...)
		s.recorded = append(s.recorded, cp)
	}
}

func TestTorznabSearchRecordsSeedDemand(t *testing.T) {
	tmsHash := strings.Repeat("e1", 20)
	pgHash := strings.Repeat("f2", 20)
	nowEpoch := uint32(time.Now().Unix())
	var failTMS atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failTMS.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"lease_expired"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(dhtms.SearchResponse{
			Docs: []dhtms.DocHit{{
				DocID: 1, InfoHashV1: tmsHash, Name: "Demand.Movie.2026.1080p",
				SizeBytes: 2_000_000_000, ContentType: 1, PublishedEpoch: nowEpoch, CreatedEpoch: nowEpoch,
			}},
		})
	}))
	defer srv.Close()

	cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
	require.NoError(t, err)
	defer cli.Close()

	pgIH, err := protocol.ParseInfoHash(pgHash)
	require.NoError(t, err)
	spy := &spyPGSearch{
		items: []search.TorrentContentResultItem{{
			TorrentContent: model.TorrentContent{
				InfoHash:    pgIH,
				ContentType: model.NewNullContentType(model.ContentTypeMovie),
				PublishedAt: time.Now().UTC(),
				Size:        1000,
				Torrent:     model.Torrent{InfoHash: pgIH, Name: "PG.Demand.Movie.2026.1080p", Size: 1000},
			},
		}},
	}
	demand := &spyDemandRecorder{}
	adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil).WithSeedDemand(demand)

	_, err = adp.Search(context.Background(), torznab.SearchRequest{Type: torznab.FunctionSearch, Query: "demand"})
	require.NoError(t, err)
	require.Len(t, demand.recorded, 1, "DH-TMS Torznab search must record returned v1 hash into seed demand")

	failTMS.Store(true)
	_, err = adp.Search(context.Background(), torznab.SearchRequest{Type: torznab.FunctionSearch, Query: "demand"})
	require.NoError(t, err)
	require.Len(t, demand.recorded, 2, "PG fallback Torznab search must also record returned v1 hash into seed demand")
	require.Equal(t, pgIH.Bytes(), demand.recorded[1])
}

// Every page of the feed is the matching slice of the filtered feed, however
// deep it is and however many rows the filters drop before it.
func TestTorznabDHTMSFeedPagesSurviveFilters(t *testing.T) {
	t.Setenv("ADMISSION_MODE", "legacy")
	now := uint32(time.Now().Unix())
	alive, dead := uint32(9), uint32(0)
	feed := make([]dhtms.DocHit, 2600)
	var want []string
	for i := range feed {
		seeders := &alive
		if i%5 < 3 {
			seeders = &dead
		} else {
			want = append(want, fmt.Sprintf("Synthetic.Film.%04d.1080p", i))
		}
		feed[i] = dhtms.DocHit{
			DocID: uint32(i), InfoHashV1: fmt.Sprintf("%040x", i+1), Name: fmt.Sprintf("Synthetic.Film.%04d.1080p", i),
			SizeBytes: 1 << 30, ContentType: 1, Resolution: 6, PublishedEpoch: now - uint32(i), CreatedEpoch: now, Seeders: seeders,
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req dhtms.RSSRequest
		if r.URL.Path != "/v1/rss" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Limit > 500 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		from := min(req.Offset, len(feed))
		_ = json.NewEncoder(w).Encode(dhtms.RSSResponse{Docs: feed[from:min(from+req.Limit, len(feed))]})
	}))
	defer srv.Close()
	cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
	require.NoError(t, err)
	defer cli.Close()
	spy := &spyPGSearch{}
	adp := NewWithFilters(spy, nil, false, nil, FreshnessConfig{HideZeroSeeders: true}).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

	for offset := 0; offset <= len(want)+100; offset += 100 {
		res, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type: torznab.FunctionMovie, Profile: torznab.ProfileDefault, Offset: model.NewNullUint(uint(offset)),
		})
		require.NoError(t, err)
		got := make([]string, 0, 100)
		for _, item := range res.Channel.Items {
			got = append(got, item.Title)
		}
		from := min(offset, len(want))
		require.Equal(t, want[from:min(from+100, len(want))], got, "offset %d", offset)
	}
	require.Zero(t, spy.calls.Load(), "the daemon serves every page")
}

func TestTorznabDHTMSTextYearWideningAndPGFallback(t *testing.T) {
	t.Setenv("ADMISSION_MODE", "legacy")
	now := uint32(time.Now().Unix())
	pgIH, err := protocol.ParseInfoHash(strings.Repeat("f1", 20))
	require.NoError(t, err)
	pgFallbackItems := []search.TorrentContentResultItem{{
		TorrentContent: model.TorrentContent{
			InfoHash:    pgIH,
			ContentType: model.NewNullContentType(model.ContentTypeMovie),
			PublishedAt: time.Now().UTC(),
			Size:        1 << 30,
			Torrent:     model.Torrent{InfoHash: pgIH, Name: "PG.Year.Fallback.2021.1080p", Size: 1 << 30},
		},
	}}

	makeDocs := func(total int, rightYear func(i int) bool) ([]dhtms.DocHit, []string) {
		docs := make([]dhtms.DocHit, total)
		var want []string
		for i := range docs {
			yr := uint16(1999)
			if rightYear(i) {
				yr = 2021
				want = append(want, fmt.Sprintf("Synthetic.Text.%04d.2021.1080p", i))
			}
			docs[i] = dhtms.DocHit{
				DocID:          uint32(i + 1),
				InfoHashV1:     fmt.Sprintf("%040x", i+1),
				Name:           fmt.Sprintf("Synthetic.Text.%04d.%d.1080p", i, yr),
				SizeBytes:      1 << 30,
				ContentType:    1,
				Resolution:     6,
				Year:           yr,
				PublishedEpoch: now - uint32(i),
				CreatedEpoch:   now,
			}
		}
		return docs, want
	}

	t.Run("280 matches first 200 wrong year last 80 right year widens to 500 without PG", func(t *testing.T) {
		docs, want := makeDocs(280, func(i int) bool { return i >= 200 })
		var mu sync.Mutex
		var seenLimits []int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req dhtms.SearchRequest
			if r.URL.Path != "/v1/search" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Limit <= 0 || req.Limit > 500 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			seenLimits = append(seenLimits, req.Limit)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(dhtms.SearchResponse{Docs: docs[:min(req.Limit, len(docs))]})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{items: pgFallbackItems}
		adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		res, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			Query:   "synthetic text",
			Year:    model.NewNullInt(2021),
			Profile: torznab.ProfileDefault,
		})
		require.NoError(t, err)
		require.Zero(t, spy.calls.Load(), "widening up to 500 must serve 280-match result directly")
		mu.Lock()
		require.Equal(t, []int{200, 500}, seenLimits, "progressive widening must stay bounded by 500")
		mu.Unlock()
		got := make([]string, 0, len(res.Channel.Items))
		for _, item := range res.Channel.Items {
			got = append(got, item.Title)
		}
		require.Equal(t, want, got)
		require.Equal(t, uint(80), res.Channel.Response.Total)

		// Paginate through the 80 surviving matches with limit=50.
		for _, tc := range []struct {
			offset    uint
			wantSlice []string
			wantTotal uint
		}{
			{0, want[:50], 51},
			{50, want[50:], 80},
			{100, nil, 0},
		} {
			page, err := adp.Search(context.Background(), torznab.SearchRequest{
				Type:    torznab.FunctionMovie,
				Query:   "synthetic text",
				Year:    model.NewNullInt(2021),
				Profile: torznab.ProfileDefault,
				Limit:   model.NewNullUint(50),
				Offset:  model.NewNullUint(tc.offset),
			})
			require.NoError(t, err)
			var titles []string
			for _, item := range page.Channel.Items {
				titles = append(titles, item.Title)
			}
			require.Equal(t, tc.wantSlice, titles, "offset %d", tc.offset)
			require.Equal(t, tc.wantTotal, page.Channel.Response.Total, "offset %d total", tc.offset)
		}
		require.Zero(t, spy.calls.Load())
	})

	t.Run("600 matches truncated at 500 falls back to PG when page or hasNext could be affected", func(t *testing.T) {
		// Case A: first 500 wrong year, last 100 right year -> page affected -> PG fallback.
		docsEmptyIn500, _ := makeDocs(600, func(i int) bool { return i >= 500 })
		// Case B: first 400 wrong year, next 100 right year (400..499), last 100 right year (500..599).
		// limit=100 needs 101 surviving items to prove HasNextPage -> falls back to PG.
		// limit=99 needs 100 surviving items -> served directly with HasNextPage=true.
		docsBoundary, wantBoundary := makeDocs(600, func(i int) bool { return i >= 400 })

		var activeDocs []dhtms.DocHit
		var mu sync.Mutex
		var seenLimits []int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req dhtms.SearchRequest
			if r.URL.Path != "/v1/search" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Limit <= 0 || req.Limit > 500 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			seenLimits = append(seenLimits, req.Limit)
			cur := activeDocs
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(dhtms.SearchResponse{Docs: cur[:min(req.Limit, len(cur))]})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{items: pgFallbackItems}
		adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		mu.Lock()
		activeDocs = docsEmptyIn500
		seenLimits = nil
		mu.Unlock()
		resA, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			Query:   "synthetic text",
			Year:    model.NewNullInt(2021),
			Profile: torznab.ProfileDefault,
		})
		require.NoError(t, err)
		require.Equal(t, int32(1), spy.calls.Load(), "truncation beyond 500 must fall back to PG")
		require.Len(t, resA.Channel.Items, 1)
		require.Equal(t, "PG.Year.Fallback.2021.1080p", resA.Channel.Items[0].Title)
		mu.Lock()
		require.Equal(t, []int{200, 500}, seenLimits)
		activeDocs = docsBoundary
		seenLimits = nil
		mu.Unlock()

		// Exactly 100 surviving in 500 with limit=100 cannot prove HasNextPage -> PG fallback.
		resB, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			Query:   "synthetic text",
			Year:    model.NewNullInt(2021),
			Profile: torznab.ProfileDefault,
			Limit:   model.NewNullUint(100),
		})
		require.NoError(t, err)
		require.Equal(t, int32(2), spy.calls.Load(), "uncertain HasNextPage at 500 cap must fall back to PG")
		require.Equal(t, "PG.Year.Fallback.2021.1080p", resB.Channel.Items[0].Title)

		// With limit=99, 100 surviving in 500 proves both page and HasNextPage=true -> no PG fallback.
		resC, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			Query:   "synthetic text",
			Year:    model.NewNullInt(2021),
			Profile: torznab.ProfileDefault,
			Limit:   model.NewNullUint(99),
		})
		require.NoError(t, err)
		require.Equal(t, int32(2), spy.calls.Load(), "99-item page with 100 surviving needs no PG fallback")
		require.Len(t, resC.Channel.Items, 99)
		require.Equal(t, wantBoundary[0], resC.Channel.Items[0].Title)
		require.Equal(t, wantBoundary[98], resC.Channel.Items[98].Title)
		require.Equal(t, uint(100), resC.Channel.Response.Total, "HasNextPage must be true")
	})
}

func TestTorznabDHTMSIDLookupUHDWideningLinkedFirstAndFallback(t *testing.T) {
	t.Setenv("ADMISSION_MODE", "legacy")
	now := uint32(time.Now().Unix())
	pgIH, err := protocol.ParseInfoHash(strings.Repeat("f2", 20))
	require.NoError(t, err)
	pgFallbackItems := []search.TorrentContentResultItem{{
		TorrentContent: model.TorrentContent{
			InfoHash:        pgIH,
			ContentType:     model.NewNullContentType(model.ContentTypeMovie),
			VideoResolution: model.NewNullVideoResolution(model.VideoResolutionV2160p),
			PublishedAt:     time.Now().UTC(),
			Size:            20 << 30,
			Torrent:         model.Torrent{InfoHash: pgIH, Name: "PG.ID.UHD.Fallback.2160p", Size: 20 << 30},
		},
	}}

	res1080p := dhtms.ResolutionToCode("1080p")
	res2160p := dhtms.ResolutionToCode("2160p")
	makeMovieHits := func(prefix string, startID, count int, isUHD func(i int) bool) ([]dhtms.DocHit, []string) {
		hits := make([]dhtms.DocHit, count)
		var want []string
		for i := range hits {
			resCode := res1080p
			label := "1080p"
			if isUHD(i) {
				resCode = res2160p
				label = "2160p"
			}
			name := fmt.Sprintf("%s.%04d.%s", prefix, i, label)
			if isUHD(i) {
				want = append(want, name)
			}
			hits[i] = dhtms.DocHit{
				DocID:          uint32(startID + i),
				InfoHashV1:     fmt.Sprintf("%040x", startID+i),
				Name:           name,
				SizeBytes:      10 << 30,
				ContentType:    1,
				Resolution:     resCode,
				Year:           2024,
				PublishedEpoch: now - uint32(i),
				CreatedEpoch:   now,
			}
		}
		return hits, want
	}

	t.Run("ID plus UHD 280 linked matches widens to 500 without PG", func(t *testing.T) {
		linked, want := makeMovieHits("Linked.UHD", 1, 280, func(i int) bool { return i >= 200 })
		var mu sync.Mutex
		var seenLimits []int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req dhtms.LookupRequest
			if r.URL.Path != "/v1/lookup" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Limit <= 0 || req.Limit > 500 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			seenLimits = append(seenLimits, req.Limit)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{
				EntityFound: true,
				Linked:      linked[:min(req.Limit, len(linked))],
			})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{items: pgFallbackItems}
		adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		res, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			IMDBID:  model.NewNullString("tt0000280"),
			Cats:    []int{torznab.CategoryMoviesUHD.ID},
			Profile: torznab.ProfileDefault,
		})
		require.NoError(t, err)
		require.Zero(t, spy.calls.Load())
		mu.Lock()
		require.Equal(t, []int{200, 500}, seenLimits)
		mu.Unlock()
		got := make([]string, 0, len(res.Channel.Items))
		for _, item := range res.Channel.Items {
			got = append(got, item.Title)
		}
		require.Equal(t, want, got)
		require.Equal(t, uint(80), res.Channel.Response.Total)
	})

	t.Run("multi-ID preserves linked-first when second ID linked is truncated behind unlinked matches", func(t *testing.T) {
		// imdb (ref0) has 5 non-UHD linked + 20 UHD unlinked (complete at 200).
		// tmdb (ref1) has 250 linked (first 200 1080p, last 50 UHD — truncated at 200).
		imdbLinked, _ := makeMovieHits("IMDB.Linked", 1000, 5, func(int) bool { return false })
		imdbUnlinked, wantUnlinked := makeMovieHits("IMDB.Unlinked", 2000, 20, func(int) bool { return true })
		tmdbLinked, wantLinked := makeMovieHits("TMDB.Linked", 3000, 250, func(i int) bool { return i >= 200 })

		var mu sync.Mutex
		callsBySource := map[string][]int{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req dhtms.LookupRequest
			if r.URL.Path != "/v1/lookup" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Limit <= 0 || req.Limit > 500 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			callsBySource[req.ContentSource] = append(callsBySource[req.ContentSource], req.Limit)
			mu.Unlock()
			switch req.ContentSource {
			case "imdb":
				l := imdbLinked[:min(req.Limit, len(imdbLinked))]
				rem := max(0, req.Limit-len(l))
				u := imdbUnlinked[:min(rem, len(imdbUnlinked))]
				_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{EntityFound: true, Linked: l, Unlinked: u})
			case "tmdb":
				l := tmdbLinked[:min(req.Limit, len(tmdbLinked))]
				_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{EntityFound: true, Linked: l})
			default:
				_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{EntityFound: false})
			}
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{items: pgFallbackItems}
		adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		// First page (limit=10): MUST widen tmdb so linked UHD precedes imdb's unlinked UHD!
		res1, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			IMDBID:  model.NewNullString("tt0000001"),
			TMDBID:  model.NewNullString("2"),
			Cats:    []int{torznab.CategoryMoviesUHD.ID},
			Profile: torznab.ProfileDefault,
			Limit:   model.NewNullUint(10),
		})
		require.NoError(t, err)
		require.Zero(t, spy.calls.Load())
		mu.Lock()
		require.Equal(t, []int{200}, callsBySource["imdb"], "complete sibling ID must not be re-queried on widening")
		require.Equal(t, []int{200, 500}, callsBySource["tmdb"], "truncated sibling ID must widen to 500")
		mu.Unlock()
		got1 := make([]string, 0, len(res1.Channel.Items))
		for _, item := range res1.Channel.Items {
			got1 = append(got1, item.Title)
		}
		require.Equal(t, wantLinked[:10], got1)
		require.Equal(t, uint(11), res1.Channel.Response.Total)

		// Page spanning linked -> unlinked boundary (offset=40, limit=30 -> 10 linked + 20 unlinked).
		res2, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			IMDBID:  model.NewNullString("tt0000001"),
			TMDBID:  model.NewNullString("2"),
			Cats:    []int{torznab.CategoryMoviesUHD.ID},
			Profile: torznab.ProfileDefault,
			Limit:   model.NewNullUint(30),
			Offset:  model.NewNullUint(40),
		})
		require.NoError(t, err)
		require.Zero(t, spy.calls.Load())
		got2 := make([]string, 0, len(res2.Channel.Items))
		for _, item := range res2.Channel.Items {
			got2 = append(got2, item.Title)
		}
		wantBoundary := append(append([]string(nil), wantLinked[40:]...), wantUnlinked...)
		require.Equal(t, wantBoundary, got2)
		require.Equal(t, uint(70), res2.Channel.Response.Total)
	})

	t.Run("ID plus UHD beyond 500 falls back to PG", func(t *testing.T) {
		linked, _ := makeMovieHits("Deep.UHD", 5000, 600, func(i int) bool { return i >= 500 })
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req dhtms.LookupRequest
			if r.URL.Path != "/v1/lookup" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Limit <= 0 || req.Limit > 500 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{
				EntityFound: true,
				Linked:      linked[:min(req.Limit, len(linked))],
			})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{items: pgFallbackItems}
		adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		res, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			IMDBID:  model.NewNullString("tt0000600"),
			Cats:    []int{torznab.CategoryMoviesUHD.ID},
			Profile: torznab.ProfileDefault,
		})
		require.NoError(t, err)
		require.Equal(t, int32(1), spy.calls.Load())
		require.Len(t, res.Channel.Items, 1)
		require.Equal(t, "PG.ID.UHD.Fallback.2160p", res.Channel.Items[0].Title)
	})

	t.Run("TV ID plus UHD filters wrong content type and preserves TV types across widening", func(t *testing.T) {
		ctMovie := dhtms.ContentTypeToCode(string(model.ContentTypeMovie))
		ctTV := dhtms.ContentTypeToCode(string(model.ContentTypeTvShow))
		linked := make([]dhtms.DocHit, 260)
		var want []string
		for i := range linked {
			ct := ctTV
			resCode := res1080p
			if i < 100 {
				// Wrong content type even with UHD resolution must stay filtered out.
				ct = ctMovie
				resCode = res2160p
			} else if i >= 220 {
				resCode = res2160p
				want = append(want, fmt.Sprintf("TV.Show.S01E%02d.2160p", i))
			}
			linked[i] = dhtms.DocHit{
				DocID:          uint32(7000 + i),
				InfoHashV1:     fmt.Sprintf("%040x", 7000+i),
				Name:           fmt.Sprintf("TV.Show.S01E%02d.2160p", i),
				SizeBytes:      4 << 30,
				ContentType:    ct,
				Resolution:     resCode,
				Year:           2024,
				PublishedEpoch: now - uint32(i),
				CreatedEpoch:   now,
			}
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req dhtms.LookupRequest
			if r.URL.Path != "/v1/lookup" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Limit <= 0 || req.Limit > 500 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{
				EntityFound: true,
				Linked:      linked[:min(req.Limit, len(linked))],
			})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{}
		adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		res, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionTV,
			TMDBID:  model.NewNullString("95479"),
			Cats:    []int{torznab.CategoryTVUHD.ID},
			Profile: torznab.ProfileDefault,
		})
		require.NoError(t, err)
		require.Zero(t, spy.calls.Load())
		got := make([]string, 0, len(res.Channel.Items))
		for _, item := range res.Channel.Items {
			got = append(got, item.Title)
			require.Equal(t, model.ContentTypeTvShow.Label(), item.Category)
		}
		require.Equal(t, want, got)
		require.Equal(t, uint(len(want)), res.Channel.Response.Total)
	})
}

func TestTorznabDHTMSTextFilteredPagesStablePaginationAndFreshness(t *testing.T) {
	t.Setenv("ADMISSION_MODE", "legacy")
	now := uint32(time.Now().Unix())
	alive, dead := uint32(9), uint32(0)

	makeDocs := func(total int) ([]dhtms.DocHit, []string, map[string]struct{}) {
		docs := make([]dhtms.DocHit, total)
		var want []string
		deadHashes := make(map[string]struct{})
		for i := range docs {
			h := fmt.Sprintf("%040x", i+1)
			seeders := &alive
			switch {
			case i%5 < 2:
				// Zero seeders -> dropped by freshness.
				seeders = &dead
			case i%5 == 2:
				// Marked dead -> dropped by liveness.
				deadHashes[h] = struct{}{}
			default:
				want = append(want, fmt.Sprintf("Synthetic.Paged.%04d.1080p", i))
			}
			docs[i] = dhtms.DocHit{
				DocID:          uint32(i + 1),
				InfoHashV1:     h,
				Name:           fmt.Sprintf("Synthetic.Paged.%04d.1080p", i),
				SizeBytes:      1 << 30,
				ContentType:    1,
				Resolution:     6,
				PublishedEpoch: now - uint32(i),
				CreatedEpoch:   now,
				Seeders:        seeders,
			}
		}
		return docs, want, deadHashes
	}

	t.Run("450 text matches with freshness and liveness paginate cleanly without short or skipped pages", func(t *testing.T) {
		docs, want, deadHashes := makeDocs(450)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req dhtms.SearchRequest
			if r.URL.Path != "/v1/search" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Limit <= 0 || req.Limit > 500 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(dhtms.SearchResponse{Docs: docs[:min(req.Limit, len(docs))]})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{}
		metrics := &stubLivenessMetrics{}
		adp := NewWithFilters(
			spy,
			stubLiveness{dead: deadHashes},
			true,
			metrics,
			FreshnessConfig{HideZeroSeeders: true},
		).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		// First page (offset=0, limit=100) widens 200 -> 500; verify liveness/freshness
		// metrics count each excluded hash once (270 dropped out of 450, not double-counted).
		res0, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			Query:   "synthetic paged",
			Profile: torznab.ProfileDefault,
			Limit:   model.NewNullUint(100),
		})
		require.NoError(t, err)
		require.Len(t, res0.Channel.Items, 100)
		require.Equal(t, uint(101), res0.Channel.Response.Total)
		require.Equal(t, 270, metrics.excluded, "widening must not double-count excluded hashes")

		// Full pagination with limit=50 across all 180 surviving matches.
		for offset := 0; offset <= len(want)+50; offset += 50 {
			res, err := adp.Search(context.Background(), torznab.SearchRequest{
				Type:    torznab.FunctionMovie,
				Query:   "synthetic paged",
				Profile: torznab.ProfileDefault,
				Limit:   model.NewNullUint(50),
				Offset:  model.NewNullUint(uint(offset)),
			})
			require.NoError(t, err)
			got := make([]string, 0, 50)
			for _, item := range res.Channel.Items {
				got = append(got, item.Title)
			}
			from := min(offset, len(want))
			require.Equal(t, want[from:min(from+50, len(want))], got, "offset %d", offset)
		}
		require.Zero(t, spy.calls.Load())

		// With reranker enabled, slicing before reranking keeps pages disjoint and complete.
		rankedAdp := NewWithFiltersAndRanker(
			spy,
			stubLiveness{dead: deadHashes},
			true,
			nil,
			FreshnessConfig{HideZeroSeeders: true},
			reverseReranker{},
		).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)
		seenTitles := make(map[string]struct{}, len(want))
		for offset := 0; offset < len(want); offset += 50 {
			res, err := rankedAdp.Search(context.Background(), torznab.SearchRequest{
				Type:    torznab.FunctionMovie,
				Query:   "synthetic paged",
				Profile: torznab.ProfileDefault,
				Limit:   model.NewNullUint(50),
				Offset:  model.NewNullUint(uint(offset)),
			})
			require.NoError(t, err)
			for _, item := range res.Channel.Items {
				_, dup := seenTitles[item.Title]
				require.False(t, dup, "duplicate item %s across reranked pages", item.Title)
				seenTitles[item.Title] = struct{}{}
			}
		}
		require.Len(t, seenTitles, len(want), "reranked pagination must cover every match without skips")
		require.Zero(t, spy.calls.Load())
	})

	t.Run("800 filtered text matches serve page 0 from DH-TMS and fall back to PG on page 1", func(t *testing.T) {
		docs, want, deadHashes := makeDocs(800)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req dhtms.SearchRequest
			if r.URL.Path != "/v1/search" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Limit <= 0 || req.Limit > 500 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(dhtms.SearchResponse{Docs: docs[:min(req.Limit, len(docs))]})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{}
		adp := NewWithFilters(
			spy,
			stubLiveness{dead: deadHashes},
			true,
			nil,
			FreshnessConfig{HideZeroSeeders: true},
		).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		// Page 0 (limit=100, offset=0): 500 docs yield 200 alive (>= 101) -> DH-TMS serves directly.
		page0, err := adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			Query:   "synthetic paged",
			Profile: torznab.ProfileDefault,
			Limit:   model.NewNullUint(100),
		})
		require.NoError(t, err)
		require.Zero(t, spy.calls.Load())
		require.Len(t, page0.Channel.Items, 100)
		require.Equal(t, want[0], page0.Channel.Items[0].Title)
		require.Equal(t, want[99], page0.Channel.Items[99].Title)
		require.Equal(t, uint(101), page0.Channel.Response.Total)

		// Page 1 (limit=100, offset=100): 500 docs yield 200 alive (< 201) -> falls back to PG.
		_, err = adp.Search(context.Background(), torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			Query:   "synthetic paged",
			Profile: torznab.ProfileDefault,
			Limit:   model.NewNullUint(100),
			Offset:  model.NewNullUint(100),
		})
		require.NoError(t, err)
		require.Equal(t, int32(1), spy.calls.Load())
	})
}

type cancelingLiveness struct {
	cancel context.CancelFunc
}

func (c cancelingLiveness) DeadSet(ctx context.Context, _ [][]byte) (map[string]struct{}, error) {
	c.cancel()
	return nil, ctx.Err()
}

func TestTorznabDHTMSHonoursContextOnWideningAndFallback(t *testing.T) {
	t.Setenv("ADMISSION_MODE", "legacy")
	now := uint32(time.Now().Unix())
	wrongYear := make([]dhtms.DocHit, 280)
	for i := range wrongYear {
		wrongYear[i] = dhtms.DocHit{
			DocID:          uint32(i + 1),
			InfoHashV1:     fmt.Sprintf("%040x", i+1),
			Name:           fmt.Sprintf("Synthetic.Cancel.%04d.1999.1080p", i),
			SizeBytes:      1 << 30,
			ContentType:    1,
			Resolution:     6,
			Year:           1999,
			PublishedEpoch: now - uint32(i),
			CreatedEpoch:   now,
		}
	}

	t.Run("pre-canceled context makes zero DH-TMS and zero PG calls", func(t *testing.T) {
		var rpcCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rpcCount.Add(1)
			_ = json.NewEncoder(w).Encode(dhtms.SearchResponse{})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{}
		adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = adp.Search(ctx, torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			Query:   "synthetic cancel",
			Year:    model.NewNullInt(2021),
			Profile: torznab.ProfileDefault,
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, rpcCount.Load())
		require.Zero(t, spy.calls.Load())
	})

	t.Run("canceled between text widening steps stops widening and skips PG fallback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var rpcCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req dhtms.SearchRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			rpcCount.Add(1)
			cancel()
			_ = json.NewEncoder(w).Encode(dhtms.SearchResponse{Docs: wrongYear[:min(req.Limit, len(wrongYear))]})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{}
		adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		_, err = adp.Search(ctx, torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			Query:   "synthetic cancel",
			Year:    model.NewNullInt(2021),
			Profile: torznab.ProfileDefault,
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, int32(1), rpcCount.Load(), "must not issue widening request after context cancellation")
		require.Zero(t, spy.calls.Load(), "must not fall back to PG after context cancellation")
	})

	t.Run("canceled between ID widening steps stops widening and skips PG fallback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var rpcCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req dhtms.LookupRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			rpcCount.Add(1)
			cancel()
			_ = json.NewEncoder(w).Encode(dhtms.LookupResponse{
				EntityFound: true,
				Linked:      wrongYear[:min(req.Limit, len(wrongYear))],
			})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{}
		adp := New(spy).WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		_, err = adp.Search(ctx, torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			IMDBID:  model.NewNullString("tt0000999"),
			Cats:    []int{torznab.CategoryMoviesUHD.ID},
			Profile: torznab.ProfileDefault,
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, int32(1), rpcCount.Load())
		require.Zero(t, spy.calls.Load())
	})

	t.Run("canceled during liveness filter aborts without PG fallback or lookup error metric", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(dhtms.SearchResponse{Docs: wrongYear[:1]})
		}))
		defer srv.Close()

		cli, err := dhtms.NewClient(dhtms.Config{Mode: dhtms.ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
		require.NoError(t, err)
		defer cli.Close()
		spy := &spyPGSearch{}
		metrics := &stubLivenessMetrics{}
		adp := NewWithLiveness(spy, cancelingLiveness{cancel: cancel}, true, metrics).
			WithDHTMS(cli, nil, dhtms.NewMetrics(), nil)

		_, err = adp.Search(ctx, torznab.SearchRequest{
			Type:    torznab.FunctionMovie,
			Query:   "synthetic cancel",
			Profile: torznab.ProfileDefault,
		})
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, spy.calls.Load())
		require.Zero(t, metrics.errors)
	})
}
