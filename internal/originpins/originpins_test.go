package originpins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/stretchr/testify/require"
)

func buildV1TorrentBytes(t *testing.T, name string, files []map[string]any, pieceLen int64, extraInfo map[string]any) ([]byte, metainfo.ValidatedInfo) {
	t.Helper()
	return buildV1TorrentBytesWithSeed(t, name, files, pieceLen, extraInfo, name)
}

func buildV1TorrentBytesWithSeed(t *testing.T, name string, files []map[string]any, pieceLen int64, extraInfo map[string]any, seed string) ([]byte, metainfo.ValidatedInfo) {
	t.Helper()
	var total int64
	for _, f := range files {
		total += f["length"].(int64)
	}
	nPieces := (total + pieceLen - 1) / pieceLen
	pieces := make([]byte, nPieces*20)
	for i := int64(0); i < nPieces; i++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", seed, i)))
		copy(pieces[i*20:(i+1)*20], sum[:20])
	}
	info := map[string]any{
		"name":         name,
		"piece length": pieceLen,
		"pieces":       string(pieces),
		"files":        files,
	}
	for k, v := range extraInfo {
		info[k] = v
	}
	rawTorrent, err := bencode.Marshal(map[string]any{"info": info})
	require.NoError(t, err)
	val, err := metainfo.ParseTorrentBytes(rawTorrent, nil)
	require.NoError(t, err)
	return rawTorrent, val
}

func buildHybridTorrent(t *testing.T, name string, fileName string, length int64, pieceLen int64) ([]byte, metainfo.ValidatedInfo) {
	t.Helper()
	require.LessOrEqual(t, length, pieceLen, "single-piece hybrid helper expects length <= pieceLen")
	sum := sha256.Sum256([]byte("hybrid:" + name + ":" + fileName))
	root := sha256.Sum256([]byte(name + ":" + fileName))
	info := map[string]any{
		"meta version": int64(2),
		"name":         name,
		"piece length": pieceLen,
		"pieces":       string(sum[:20]),
		"files": []map[string]any{
			{"length": length, "path": []string{fileName}},
		},
		"file tree": map[string]any{
			fileName: map[string]any{
				"": map[string]any{
					"length":      length,
					"pieces root": string(root[:]),
				},
			},
		},
	}
	rawTorrent, err := bencode.Marshal(map[string]any{"info": info})
	require.NoError(t, err)
	val, err := metainfo.ParseTorrentBytes(rawTorrent, nil)
	require.NoError(t, err)
	require.NotNil(t, val.Identities.V1)
	require.NotNil(t, val.Identities.V2)
	return rawTorrent, val
}

func TestVerifyTorrentAgainstPin_HybridExtraFileDualPathPaddingAndSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	baseFiles := []map[string]any{
		{"length": int64(12000), "path": []string{"data-01.bin"}},
		{"length": int64(4000), "path": []string{"setup.exe"}},
	}
	_, officialV1 := buildV1TorrentBytes(t, "Synthetic RPG [Repack]", baseFiles, 16384, nil)
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	pin, err := NewPinFromValidated("origin.example.invalid", "https://origin.example.invalid/post/synthetic-rpg/", "Synthetic RPG [Repack]", officialV1, now)
	require.NoError(t, err)
	pin.ID = 42
	require.NoError(t, SignPin(&pin, priv))
	require.NoError(t, VerifyPinSignature(pin, pub))

	// 1. Exact v1 info_hash match succeeds with honest provenance copy.
	disp, method, digest, _ := VerifyTorrentAgainstPin(officialV1, pin, pub)
	require.Equal(t, DispositionMatched, disp)
	require.Equal(t, MatchMethodExactInfoHash, method)
	require.NotEmpty(t, digest)
	label := FormatProvenanceLabel(pin.OriginID, pin.LastSeenUTC)
	require.Equal(t, "Matches official post (origin.example.invalid, checked 2026-12-23)", label)
	require.NotContains(t, strings.ToLower(label), "verified safe")

	// 2. Tampering any signed field fails closed on signature verification.
	tamperedPin := pin
	tamperedPin.CanonicalURL = "https://evil.example.invalid/post/synthetic-rpg/"
	disp, _, _, detail := VerifyTorrentAgainstPin(officialV1, tamperedPin, pub)
	require.Equal(t, DispositionQuarantinedOrRevoked, disp)
	require.Equal(t, "invalid_pin_signature", detail)

	// 3. Re-wrapped torrent with benign info.source tag (different info_hash_v1,
	// identical pieces + identical exact (path, size) tree) matches via piece_tree_match
	// and produces a torrent-bound match_digest tied to info_hash!
	_, rewrappedV1 := buildV1TorrentBytes(t, "Synthetic RPG [Repack]", baseFiles, 16384, map[string]any{"source": "mirror-tracker"})
	require.NotEqual(t, officialV1.Identities.V1.Bytes(), rewrappedV1.Identities.V1.Bytes())
	disp, method, digest, _ = VerifyTorrentAgainstPin(rewrappedV1, pin, pub)
	require.Equal(t, DispositionMatched, disp)
	require.Equal(t, MatchMethodPieceTree, method)
	expectedBound := ComputeBoundContentMatchDigest(pin.ContentMatchDigest, rewrappedV1.Identities.Canonical().Bytes(), nil)
	require.Equal(t, expectedBound, digest)

	// 4. Extra-file / path-boundary manipulation (same pieces bytes, extra zero-byte file!)
	// MUST FAIL CLOSED (cannot match via piece_tree_match)!
	extraFileList := []map[string]any{
		{"length": int64(12000), "path": []string{"data-01.bin"}},
		{"length": int64(4000), "path": []string{"setup.exe"}},
		{"length": int64(0), "path": []string{"extra-lure.txt"}},
	}
	_, extraFileV1 := buildV1TorrentBytes(t, "Synthetic RPG [Repack]", extraFileList, 16384, nil)
	require.Equal(t, ComputePiecesDigest(officialV1), ComputePiecesDigest(extraFileV1))
	disp, _, _, detail = VerifyTorrentAgainstPin(extraFileV1, pin, pub)
	require.Equal(t, DispositionHybridMismatch, disp)
	require.Equal(t, "canonical_file_tree_mismatch", detail)

	// 5. P0-4 Dual-path tampering (`path` != `path.utf-8`) MUST fail closed!
	dualPathFiles := []map[string]any{
		{"length": int64(12000), "path": []string{"data-01.bin"}},
		{"length": int64(4000), "path": []string{"spoofed_hijack.dll"}, "path.utf-8": []string{"setup.exe"}},
	}
	_, dualPathV1 := buildV1TorrentBytes(t, "Synthetic RPG [Repack]", dualPathFiles, 16384, nil)
	_, err = ComputeCanonicalFileTreeDigest(dualPathV1)
	require.ErrorIs(t, err, ErrEmptyFileTree)
	disp, _, _, detail = VerifyTorrentAgainstPin(dualPathV1, pin, pub)
	require.Equal(t, DispositionUnverified, disp)
	require.Equal(t, "invalid_file_tree", detail)

	// 6. P0-4 Spoofed `attr:"p"` zero-byte extra file MUST fail closed!
	spoofPadFiles := []map[string]any{
		{"length": int64(12000), "path": []string{"data-01.bin"}},
		{"length": int64(4000), "path": []string{"setup.exe"}},
		{"length": int64(0), "path": []string{"lure.txt"}, "attr": "p"},
	}
	_, spoofPadV1 := buildV1TorrentBytes(t, "Synthetic RPG [Repack]", spoofPadFiles, 16384, nil)
	_, err = ComputeCanonicalFileTreeDigest(spoofPadV1)
	require.ErrorIs(t, err, ErrEmptyFileTree)
	disp, _, _, _ = VerifyTorrentAgainstPin(spoofPadV1, pin, pub)
	require.Equal(t, DispositionUnverified, disp)

	// 7. P0-4 Single-file torrent with slash in `name` MUST fail closed (no multi-file collision)!
	rawSlashSingle, err := bencode.Marshal(map[string]any{
		"info": map[string]any{
			"name":         "dir/file.bin",
			"length":       int64(4000),
			"piece length": int64(16384),
			"pieces":       string(make([]byte, 20)),
		},
	})
	require.NoError(t, err)
	slashSingle, err := metainfo.ParseTorrentBytes(rawSlashSingle, nil)
	require.NoError(t, err)
	_, err = ComputeCanonicalFileTreeDigest(slashSingle)
	require.ErrorIs(t, err, ErrEmptyFileTree)

	// 8. P1-4 Hybrid attack: incoming hybrid v1+v2 torrent vs a v1-only pin MUST
	// return DispositionHybridMismatch (even when v1 pieces match!).
	_, hybridTor := buildHybridTorrent(t, "Hybrid RPG", "game.bin", 12000, 16384)
	hybridV1OnlyPin := OriginPin{
		ID:                      99,
		OriginID:                "origin.example.invalid",
		CanonicalURL:            "https://origin.example.invalid/post/hybrid-rpg/",
		ReleaseSlug:             "hybrid-rpg",
		InfoHashV1:              append([]byte(nil), hybridTor.Identities.V1.Bytes()...),
		InfoHashV2:              nil,
		PieceLength:             hybridTor.Info.PieceLength,
		PiecesDigest:            ComputePiecesDigest(hybridTor),
		CanonicalFileTreeDigest: mustTreeDigest(t, hybridTor),
		FirstSeenUTC:            now,
		LastSeenUTC:             now,
		Status:                  StatusActive,
		OriginEnabled:           true,
	}
	hybridV1OnlyPin.ContentMatchDigest = ComputeContentMatchDigest(hybridV1OnlyPin.PieceLength, hybridV1OnlyPin.PiecesDigest, nil, hybridV1OnlyPin.CanonicalFileTreeDigest)
	require.NoError(t, SignPin(&hybridV1OnlyPin, priv))

	disp, _, _, detail = VerifyTorrentAgainstPin(hybridTor, hybridV1OnlyPin, pub)
	require.Equal(t, DispositionHybridMismatch, disp)
	require.Equal(t, "hybrid_pin_family_mismatch", detail)

	// Full hybrid pin matches the exact same hybrid torrent cleanly!
	fullHybridPin, err := NewPinFromValidated("origin.example.invalid", "https://origin.example.invalid/post/hybrid-rpg/", "Hybrid RPG", hybridTor, now)
	require.NoError(t, err)
	fullHybridPin.ID = 100
	require.NoError(t, SignPin(&fullHybridPin, priv))
	disp, method, _, _ = VerifyTorrentAgainstPin(hybridTor, fullHybridPin, pub)
	require.Equal(t, DispositionMatched, disp)
	require.Equal(t, MatchMethodExactInfoHash, method)

	// P1-6: V1-only torrent stripping v2 from a hybrid pin fails closed!
	_, strippedV1 := buildV1TorrentBytesWithSeed(t, "Hybrid RPG", []map[string]any{
		{"length": int64(12000), "path": []string{"game.bin"}},
	}, 16384, nil, "stripped-hybrid")
	// Force matching pieces to simulate v2-stripping attack against hybrid pin:
	strippedV1.Info.Pieces = append([]byte(nil), hybridTor.Info.Pieces...)
	disp, _, _, _ = VerifyTorrentAgainstPin(strippedV1, fullHybridPin, pub)
	require.Equal(t, DispositionHybridMismatch, disp)

	// 9. Revoked or origin_enabled=false pin fails closed.
	revoked := pin
	revoked.Status = StatusRevoked
	disp, _, _, _ = VerifyTorrentAgainstPin(officialV1, revoked, pub)
	require.Equal(t, DispositionQuarantinedOrRevoked, disp)

	killed := pin
	killed.OriginEnabled = false
	disp, _, _, _ = VerifyTorrentAgainstPin(officialV1, killed, pub)
	require.Equal(t, DispositionQuarantinedOrRevoked, disp)
}

func mustTreeDigest(t *testing.T, v metainfo.ValidatedInfo) string {
	t.Helper()
	d, err := ComputeCanonicalFileTreeDigest(v)
	require.NoError(t, err)
	return d
}

type memStore struct {
	pins     []OriginPin
	pollRuns map[string]*PollRun
	holds    map[string]time.Time
}

func (m *memStore) FindCandidatePins(_ context.Context, _ LookupQuery) ([]OriginPin, error) {
	return append([]OriginPin(nil), m.pins...), nil
}

func (m *memStore) FindPinsByOriginSlug(_ context.Context, originID, slug string) ([]OriginPin, error) {
	var out []OriginPin
	for _, p := range m.pins {
		if p.OriginID == originID && p.ReleaseSlug == slug {
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *memStore) GetPollRun(_ context.Context, originID string) (*PollRun, error) {
	if m.pollRuns == nil {
		return nil, nil
	}
	return m.pollRuns[originID], nil
}

func (m *memStore) RecordOrGetHoldFirstSeen(_ context.Context, ih []byte, _, _ string, now time.Time) (time.Time, error) {
	if m.holds == nil {
		m.holds = map[string]time.Time{}
	}
	k := hex.EncodeToString(ih)
	if existing, ok := m.holds[k]; ok {
		return existing, nil
	}
	t0 := now.UTC().Truncate(time.Second)
	m.holds[k] = t0
	return t0, nil
}

func (m *memStore) ClearHold(_ context.Context, ih []byte) error {
	delete(m.holds, hex.EncodeToString(ih))
	return nil
}

func (m *memStore) RecordPollBatch(context.Context, string, string, time.Time, []OriginPin) (PollBatchReport, error) {
	return PollBatchReport{}, nil
}
func (m *memStore) RecordPollAnomaly(context.Context, string, string, time.Time, string, bool) error {
	return nil
}
func (m *memStore) RevokePin(context.Context, int64) error         { return nil }
func (m *memStore) TripOriginKillSwitch(context.Context, string) error { return nil }

func TestVerifier_RaceSafeShortHoldBeforeImpersonation(t *testing.T) {
	store := &memStore{pollRuns: map[string]*PollRun{}}
	var pollTriggers atomic.Int32
	v := &Verifier{
		Store: store,
		Origins: []OriginConfig{{
			OriginID:    "repacks.example.invalid",
			AllowedHost: "repacks.example.invalid",
			ClaimTokens: []string{"ExampleRepack"},
			Enabled:     true,
		}},
		ShortHoldTTL: 4 * time.Hour,
		PollCooldown: time.Hour,
		OnDemandPoll: func(context.Context, string) {
			pollTriggers.Add(1)
		},
	}

	_, fakeTor := buildV1TorrentBytesWithSeed(t, "Cyber Quest [ExampleRepack]", []map[string]any{
		{"length": int64(8000), "path": []string{"fake-setup.exe"}},
	}, 16384, nil, "fake-lure-payload")
	_, unverifiedTor := buildV1TorrentBytesWithSeed(t, "Random Unpinned Game-SCENE", []map[string]any{
		{"length": int64(8000), "path": []string{"game.exe"}},
	}, 16384, nil, "unverified-payload")
	_, officialTor := buildV1TorrentBytesWithSeed(t, "Cyber Quest [ExampleRepack]", []map[string]any{
		{"length": int64(12000), "path": []string{"data-01.bin"}},
		{"length": int64(4000), "path": []string{"setup.exe"}},
	}, 16384, nil, "official-cyber-quest")

	// Realistic monotonic timestamps: t0 (first seen) < tPoll (canonical poll) < tReeval (re-evaluation)!
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	tPoll := t0.Add(2 * time.Minute)
	tReeval := t0.Add(5 * time.Minute)

	// 1. No trusted origin claimed -> DispositionUnverified (never publish regardless of age).
	res, err := v.Verify(t.Context(), unverifiedTor, "Random Unpinned Game-SCENE", t0)
	require.NoError(t, err)
	require.Equal(t, DispositionUnverified, res.Disposition)

	// 2. Claims ExampleRepack BEFORE a fresh canonical poll ran -> DispositionShortHold (4h) + triggers poll once!
	res, err = v.Verify(t.Context(), fakeTor, "Cyber Quest [ExampleRepack]", t0)
	require.NoError(t, err)
	require.Equal(t, DispositionShortHold, res.Disposition)
	require.Equal(t, 4*time.Hour, res.HoldTTL)
	require.Equal(t, "repacks.example.invalid", res.TriggerPollOriginID)
	require.EqualValues(t, 1, pollTriggers.Load())

	// 3. Fresh poll ran at tPoll (t0 < tPoll < tReeval), official post NOT yet published -> STILL ShortHold!
	store.pollRuns["repacks.example.invalid"] = &PollRun{
		OriginID:       "repacks.example.invalid",
		CanonicalHost:  "repacks.example.invalid",
		OriginEnabled:  true,
		LastAttemptUTC: tPoll,
		LastSuccessUTC: tPoll,
	}
	res, err = v.Verify(t.Context(), fakeTor, "Cyber Quest [ExampleRepack]", tReeval)
	require.NoError(t, err)
	require.Equal(t, DispositionShortHold, res.Disposition)

	// 4. Fresh poll observed the official post with a DIFFERENT hash/tree -> hard-block DispositionImpersonated!
	//    Verified with realistic tReeval > tPoll > t0 (fixes P0-2!).
	officialPin, err := NewPinFromValidated("repacks.example.invalid", "https://repacks.example.invalid/cyber-quest/", "Cyber Quest [ExampleRepack]", officialTor, tPoll)
	require.NoError(t, err)
	officialPin.ID = 7
	store.pins = append(store.pins, officialPin)

	res, err = v.Verify(t.Context(), fakeTor, "Cyber Quest [ExampleRepack]", tReeval)
	require.NoError(t, err)
	require.Equal(t, DispositionImpersonated, res.Disposition)
	require.Equal(t, "impersonated_origin_hash_mismatch", res.Detail)
}

func TestCanonicalPoller_DomainPinningSSRFRedirectsPrivateAndPartialFailure(t *testing.T) {
	rawTorrent, val := buildV1TorrentBytes(t, "Pinned PC Game [ExampleRepack]", []map[string]any{
		{"length": int64(10000), "path": []string{"data-01.bin"}},
		{"length": int64(2000), "path": []string{"setup.exe"}},
	}, 16384, nil)
	rawPrivateTorrent, _ := buildV1TorrentBytes(t, "Private PC Game", []map[string]any{
		{"length": int64(10000), "path": []string{"data-01.bin"}},
	}, 16384, map[string]any{"private": int64(1)})
	v1Hex := hex.EncodeToString(val.Identities.V1.Bytes())

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed/":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Pinned PC Game [ExampleRepack]</title>
    <link>%s/post/pinned-pc-game/</link>
    <description>magnet:?xt=urn:btih:%s</description>
    <enclosure url="%s/torrents/pinned.torrent" type="application/x-bittorrent"/>
  </item>
  <item>
    <title>Private Tracker Leak</title>
    <link>%s/post/private-game/</link>
    <enclosure url="%s/torrents/private.torrent" type="application/x-bittorrent"/>
  </item>
  <item>
    <title>Lookalike Spoof</title>
    <link>https://evil-lookalike.example.invalid/post/spoof/</link>
    <enclosure url="https://evil-lookalike.example.invalid/spoof.torrent" type="application/x-bittorrent"/>
  </item>
</channel></rss>`, srv.URL, v1Hex, srv.URL, srv.URL, srv.URL)
		case "/partial-fail-feed/":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Pinned PC Game [ExampleRepack]</title>
    <link>%s/post/pinned-pc-game/</link>
    <enclosure url="%s/torrents/pinned.torrent" type="application/x-bittorrent"/>
  </item>
  <item>
    <title>Broken Fetch Game</title>
    <link>%s/post/broken/</link>
    <enclosure url="%s/torrents/missing.torrent" type="application/x-bittorrent"/>
  </item>
</channel></rss>`, srv.URL, srv.URL, srv.URL, srv.URL)
		case "/magnet-only-feed/":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>Magnet Only Game</title>
  <link>%s/post/magnet-only/</link>
  <description>magnet:?xt=urn:btih:%s</description>
</item></channel></rss>`, srv.URL, v1Hex)
		case "/torrents/pinned.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(rawTorrent)
		case "/torrents/private.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(rawPrivateTorrent)
		case "/redirect-cross-origin/":
			http.Redirect(w, r, "https://evil.example.invalid/feed/", http.StatusFound)
		case "/bad-magnet-feed/":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><item>
  <title>Mismatch Game</title>
  <link>%s/post/mismatch/</link>
  <description>magnet:?xt=urn:btih:%s</description>
  <enclosure url="%s/torrents/pinned.torrent" type="application/x-bittorrent"/>
</item></channel></rss>`, srv.URL, strings.Repeat("f", 40), srv.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	host := u.Hostname()

	// Production poller (AllowHTTP=false) refuses plain http://, non-443 ports, and raw IP hosts.
	prodPoller := &CanonicalPoller{Client: srv.Client(), AllowHTTP: false}
	_, err = prodPoller.PollOrigin(t.Context(), OriginConfig{
		OriginID:    "origin.example.invalid",
		AllowedHost: host,
		FeedURL:     srv.URL + "/feed/",
		Enabled:     true,
	}, time.Now().UTC())
	require.ErrorIs(t, err, ErrDomainOrTLSAnomaly)

	_, err = ValidatePinnedURL("https://repacks.example.invalid:8443/feed/", "repacks.example.invalid", false)
	require.ErrorIs(t, err, ErrDomainOrTLSAnomaly)
	_, err = ValidatePinnedURL("https://repacks.example.invalid:443/feed/", "repacks.example.invalid", false)
	require.NoError(t, err)

	// SSRF public IP filter rejects loopback, private, link-local metadata, CGNAT, ULA, and v4-mapped loopback.
	for _, blockedIP := range []net.IP{
		net.IPv4(127, 0, 0, 1),
		net.IPv4(10, 0, 0, 1),
		net.IPv4(172, 16, 0, 1),
		net.IPv4(192, 168, 1, 1),
		net.IPv4(169, 254, 169, 254),
		net.IPv4(100, 64, 0, 1),
		net.IPv4(0, 0, 0, 0),
		net.IPv6loopback,
		net.IP{0xfe, 0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1},
		net.IP{0xfc, 0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1},
		net.IP{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 127, 0, 0, 1},
	} {
		require.False(t, IsPublicDialableIP(blockedIP), "expected IP %v to be blocked", blockedIP)
	}
	require.True(t, IsPublicDialableIP(net.IPv4(1, 1, 1, 1)))
	require.True(t, IsPublicDialableIP(net.IP{0x26, 0x06, 0x47, 0x00, 0x47, 0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0x11, 0x11}))

	// Hermetic test poller accepts pinned host, ignores lookalike AND private torrents, and validates .torrent.
	poller := &CanonicalPoller{Client: srv.Client(), AllowHTTP: true}
	pins, err := poller.PollOrigin(t.Context(), OriginConfig{
		OriginID:    "origin.example.invalid",
		AllowedHost: host,
		FeedURL:     srv.URL + "/feed/",
		Enabled:     true,
	}, time.Now().UTC())
	require.NoError(t, err)
	require.Len(t, pins, 1)
	require.Equal(t, val.Identities.V1.Bytes(), pins[0].InfoHashV1)
	require.Equal(t, ComputePiecesDigest(val), pins[0].PiecesDigest)
	require.NotEmpty(t, pins[0].ContentMatchDigest)

	// P1-4: Partial torrent failure MUST return ErrPartialPollFailure (never nil!) so callers
	// do NOT advance last_success_utc!
	_, err = poller.PollOrigin(t.Context(), OriginConfig{
		OriginID:    "origin.example.invalid",
		AllowedHost: host,
		FeedURL:     srv.URL + "/partial-fail-feed/",
		Enabled:     true,
	}, time.Now().UTC())
	require.ErrorIs(t, err, ErrPartialPollFailure)

	// P2-2: Feed yielding 0 verifiable .torrent pins MUST return ErrPartialPollFailure!
	_, err = poller.PollOrigin(t.Context(), OriginConfig{
		OriginID:    "origin.example.invalid",
		AllowedHost: host,
		FeedURL:     srv.URL + "/magnet-only-feed/",
		Enabled:     true,
	}, time.Now().UTC())
	require.ErrorIs(t, err, ErrPartialPollFailure)

	// Cross-host redirect triggers ErrDomainOrTLSAnomaly.
	_, err = poller.PollOrigin(t.Context(), OriginConfig{
		OriginID:    "origin.example.invalid",
		AllowedHost: host,
		FeedURL:     srv.URL + "/redirect-cross-origin/",
		Enabled:     true,
	}, time.Now().UTC())
	require.ErrorIs(t, err, ErrDomainOrTLSAnomaly)

	// Feed magnet disagreeing with official .torrent triggers ErrDomainOrTLSAnomaly.
	_, err = poller.PollOrigin(t.Context(), OriginConfig{
		OriginID:    "origin.example.invalid",
		AllowedHost: host,
		FeedURL:     srv.URL + "/bad-magnet-feed/",
		Enabled:     true,
	}, time.Now().UTC())
	require.ErrorIs(t, err, ErrDomainOrTLSAnomaly)

	// Lookalike host check fails directly.
	_, err = ValidatePinnedURL("https://repacks-evil.example.invalid/feed/", "repacks.example.invalid", false)
	require.ErrorIs(t, err, ErrDomainOrTLSAnomaly)
}
