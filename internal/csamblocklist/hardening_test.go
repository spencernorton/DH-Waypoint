package csamblocklist

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist/csamblocklisttest"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestFeedRefreshRefusesEmptyAndHTMLWipe(t *testing.T) {
	h := protocol.InfoHashV1(protocol.ID{0x11, 0x22, 0x33})
	dhHex := DoubleHashHex(h)

	var mode atomic.Int32 // 0=valid, 1=empty 200, 2=html 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode.Load() {
		case 0:
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(dhHex + "\n"))
		case 1:
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
		case 2:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html><body>Maintenance</body></html>\n"))
		}
	}))
	defer srv.Close()

	cfg := NewDefaultConfig()
	cfg.FeedUrls = []string{srv.URL}
	mgr := NewService(cfg, nil, NewMetrics())

	require.NoError(t, mgr.Refresh(context.Background()))
	require.True(t, mgr.IsBlocked(h))

	// HTTP 200 empty response must fail refresh and RETAIN cached entries.
	mode.Store(1)
	require.Error(t, mgr.Refresh(context.Background()))
	require.True(t, mgr.IsBlocked(h), "empty 200 response must not wipe cached feed entries")

	// HTTP 200 HTML page must fail refresh and RETAIN cached entries.
	mode.Store(2)
	require.Error(t, mgr.Refresh(context.Background()))
	require.True(t, mgr.IsBlocked(h), "HTML 200 response must not wipe cached feed entries")
}

func TestExporterRefusesRedirectAndEnforcesRestrictivePerms(t *testing.T) {
	var redirectTargetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetHits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	dir := filepath.Join(t.TempDir(), "csam-export")
	path := filepath.Join(dir, "csam-double-hashes.jsonl")
	cfg := NewDefaultConfig()
	cfg.ExportFilePath = path
	cfg.ExportUpstreamURL = redirector.URL
	cfg.ExportUpstreamAuthHeader = "Bearer secret"

	exp := NewExporter(cfg, nil, NewMetrics())
	exp.Record(context.Background(), model.Torrent{InfoHash: protocol.InfoHash{9, 8, 7}, Name: csamblocklisttest.BannedName()})
	require.NoError(t, exp.Close())

	require.Zero(t, redirectTargetHits.Load(), "upstream POST must refuse HTTP redirects")

	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	di, err := os.Stat(dir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), di.Mode().Perm())
}

func TestSanitizeConfigBoundsBloomAndNormalizesFeedURLs(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.BloomCapacity = 0
	cfg.BloomFalsePositiveRate = 1.0
	cfg.FeedUrls = []string{" https://a.example/feed.txt ", "https://b.example/1.txt https://c.example/2.txt"}
	san := sanitizeConfig(cfg)
	require.Greater(t, san.BloomCapacity, uint(0))
	require.Greater(t, san.BloomFalsePositiveRate, 0.0)
	require.Less(t, san.BloomFalsePositiveRate, 1.0)
	require.Equal(t, []string{"https://a.example/feed.txt", "https://b.example/1.txt", "https://c.example/2.txt"}, san.FeedUrls)

	cfg2 := NewDefaultConfig()
	cfg2.BloomFalsePositiveRate = math.NaN()
	san2 := sanitizeConfig(cfg2)
	require.Equal(t, NewDefaultConfig().BloomFalsePositiveRate, san2.BloomFalsePositiveRate)
}

func TestObserveImmediatelyUpdatesEntriesGauge(t *testing.T) {
	metrics := NewMetrics()
	mgr := New(NewDefaultConfig(), nil, metrics, nil, nil)
	mgr.Observe(context.Background(), "crawler", protocol.InfoHashV1(protocol.ID{1, 2, 3}))
	require.Equal(t, float64(1), testutil.ToFloat64(metrics.EntriesGauge))
	require.Equal(t, float64(1), testutil.ToFloat64(metrics.FeedEntriesGauge.WithLabelValues("local")))
}
