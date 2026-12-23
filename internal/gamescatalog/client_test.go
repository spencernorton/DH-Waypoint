package gamescatalog

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/stretchr/testify/require"
)

func TestIGDBClientLookupSearchAndSecurity(t *testing.T) {
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/games":
			raw, _ := io.ReadAll(r.Body)
			lastBody = string(raw)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"id":119388,"name":"The Legend of Zelda: Tears of the Kingdom","first_release_date":1683849600,"platforms":[130],"total_rating_count":420,"rating":94.2,"category":0},
				{"id":999999,"name":"Some DLC","first_release_date":1683849600,"platforms":[130],"category":1}
			]`))
		case "/redirect-evil":
			http.Redirect(w, r, "https://evil.example.invalid/steal", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewIGDBClient(srv.URL, "cid", "tok", srv.Client())
	client.limiter.minGap = 0

	rec, err := client.LookupByID(context.Background(), "119388")
	require.NoError(t, err)
	require.Equal(t, model.SourceIGDB, rec.Source)
	require.Equal(t, "119388", rec.ID)
	require.Equal(t, "The Legend of Zelda: Tears of the Kingdom", rec.Title)
	require.Equal(t, 2023, rec.ReleaseYear)
	require.Equal(t, []string{parsers.GamePlatformSwitch}, rec.Platforms)
	require.False(t, rec.DATVerified, "IGDB lookup must never claim DATVerified")

	// Apicalypse injection attempt must be escaped safely.
	recs, err := client.Search(context.Background(), `Zelda"; where id = 1; --`, parsers.GamePlatformSwitch, 2023)
	require.NoError(t, err)
	require.Len(t, recs, 1, "DLC category=1 entry must be filtered out")
	require.NotContains(t, lastBody, `Zelda"; where`)
	require.Contains(t, lastBody, `search "Zelda\"  where id = 1  --"`)

	// Reject malformed / userinfo-bearing base URLs.
	badURL := (&url.URL{Scheme: "https", User: url.User("alice"), Host: "evil.example.invalid"}).String()
	bad := NewIGDBClient(badURL, "cid", "tok", nil)
	_, err = bad.LookupByID(context.Background(), "119388")
	require.Error(t, err)

	// Cross-origin redirects must be blocked.
	redirClient := NewIGDBClient(srv.URL+"/redirect-evil", "cid", "tok", srv.Client())
	redirClient.limiter.minGap = 0
	// Force redirect by hitting /redirect-evil directly via LookupByID on server that redirects /games
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.invalid/games", http.StatusFound)
	}))
	defer redirSrv.Close()
	cRedir := NewIGDBClient(redirSrv.URL, "cid", "tok", redirSrv.Client())
	cRedir.limiter.minGap = 0
	_, err = cRedir.LookupByID(context.Background(), "119388")
	require.Error(t, err)
	require.Contains(t, err.Error(), "cross-origin")
}

func TestSteamClientLookupAndAdultDescriptor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/appdetails":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"1245620": {
					"success": true,
					"data": {
						"type": "game",
						"name": "ELDEN RING",
						"short_description": "Action RPG",
						"release_date": {"date": "Feb 24, 2022"},
						"content_descriptors": {"ids": []}
					}
				}
			}`))
		case "/api/storesearch/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"id":1245620,"type":"app","name":"ELDEN RING"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewSteamClient(srv.URL, srv.Client())
	client.limiter.minGap = 0

	rec, err := client.LookupByID(context.Background(), "1245620")
	require.NoError(t, err)
	require.Equal(t, model.SourceSteam, rec.Source)
	require.Equal(t, "1245620", rec.ID)
	require.Equal(t, 2022, rec.ReleaseYear)
	require.Equal(t, []string{parsers.GamePlatformPC}, rec.Platforms)
	require.False(t, rec.Adult)
	require.False(t, rec.DATVerified)

	// Console platform search skips Steam cleanly.
	recs, err := client.Search(context.Background(), "ELDEN RING", parsers.GamePlatformSwitch, 2022)
	require.NoError(t, err)
	require.Empty(t, recs)

	recs, err = client.Search(context.Background(), "ELDEN RING", parsers.GamePlatformPC, 2022)
	require.NoError(t, err)
	require.Len(t, recs, 1)
}

func TestLogiqxDATIndexHonestDATVerificationInvariant(t *testing.T) {
	sampleDAT := `<?xml version="1.0"?>
<datafile>
  <header>
    <name>Nintendo - Nintendo Switch (Digital)</name>
    <description>No-Intro Switch DAT</description>
  </header>
  <game name="Super Mario Odyssey (USA) [0100000000010000]">
    <serial>0100000000010000</serial>
    <rom name="Super Mario Odyssey (USA).nsp" size="5700000000" crc="1a2b3c4d" md5="0123456789abcdef0123456789abcdef" sha1="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"/>
  </game>
</datafile>`

	idx, err := ParseLogiqxDAT(strings.NewReader(sampleDAT), model.SourceNoIntro, "")
	require.NoError(t, err)

	// Metadata-only lookups (Search / LookupByTitleID / LookupByID) MUST NEVER claim DATVerified.
	byTID, err := idx.LookupByTitleID(context.Background(), parsers.GamePlatformSwitch, "0100000000010000")
	require.NoError(t, err)
	require.Equal(t, "Super Mario Odyssey", byTID.Title)
	require.Equal(t, []string{parsers.GamePlatformSwitch}, byTID.Platforms)
	require.False(t, byTID.DATVerified, "TitleID lookup must NOT assert DATVerified")

	bySearch, err := idx.Search(context.Background(), "Super Mario Odyssey", parsers.GamePlatformSwitch, 0)
	require.NoError(t, err)
	require.Len(t, bySearch, 1)
	require.False(t, bySearch[0].DATVerified, "Title search must NOT assert DATVerified")

	// Wrong size fails cryptographic verification.
	_, ok := idx.VerifyCryptographicHash(12345, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "1a2b3c4d", "")
	require.False(t, ok)

	// Wrong CRC32 fails cryptographic verification.
	_, ok = idx.VerifyCryptographicHash(5700000000, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "deadbeef", "")
	require.False(t, ok)

	// Non-hex SHA1 fails cryptographic verification.
	_, ok = idx.VerifyCryptographicHash(5700000000, strings.Repeat("z", 40), "1a2b3c4d", "")
	require.False(t, ok)

	// Exact decoded size + SHA1 + CRC32 + MD5 passes and sets DATVerified=true.
	verified, ok := idx.VerifyCryptographicHash(
		5700000000,
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"1a2b3c4d",
		"0123456789abcdef0123456789abcdef",
	)
	require.True(t, ok)
	require.True(t, verified.DATVerified)
	require.Equal(t, model.SourceNoIntro, verified.DATSource)
	require.Equal(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", verified.DATSHA1)

	// P2-4: Canonical No-Intro NES and Redump Sony - PlayStation headers auto-detect cleanly.
	nesDAT := `<datafile><header><name>Nintendo - Nintendo Entertainment System</name></header><game name="Super Mario Bros. (World)"><rom name="Super Mario Bros. (World).nes" size="40976" crc="3337ec46" sha1="facee9c577a5262dbe33ac4930bb0b58c8c037f7"/></game></datafile>`
	nesIdx, err := ParseLogiqxDAT(strings.NewReader(nesDAT), model.SourceNoIntro, "")
	require.NoError(t, err)
	nesRecs, err := nesIdx.Search(context.Background(), "Super Mario Bros", parsers.GamePlatformNES, 0)
	require.NoError(t, err)
	require.Len(t, nesRecs, 1)
	require.Equal(t, []string{parsers.GamePlatformNES}, nesRecs[0].Platforms)

	ps1DAT := `<datafile><header><name>Sony - PlayStation</name></header><game name="Metal Gear Solid (USA)"><rom name="Metal Gear Solid (USA).chd" size="500000000" crc="11223344" sha1="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"/></game></datafile>`
	ps1Idx, err := ParseLogiqxDAT(strings.NewReader(ps1DAT), model.SourceRedump, "")
	require.NoError(t, err)
	ps1Recs, err := ps1Idx.Search(context.Background(), "Metal Gear Solid", parsers.GamePlatformPS1, 0)
	require.NoError(t, err)
	require.Len(t, ps1Recs, 1)
	require.Equal(t, []string{parsers.GamePlatformPS1}, ps1Recs[0].Platforms)
}
