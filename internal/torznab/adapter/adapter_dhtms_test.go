package adapter

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
