package seeds

import (
	"context"
	"testing"

	"github.com/anacrolix/torrent/types/infohash"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestRunnerEnqueueImmediateAndRunImmediate(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.Enabled = true
	cfg.TrackerUrls = []string{"udp://tracker-a.invalid:1337/announce"}

	metrics := NewMetrics()
	r := NewRunner(cfg, nil, metrics, nil, zap.NewNop().Sugar())

	// Non-20-byte hashes are ignored without incrementing queued counter.
	r.EnqueueImmediate([]byte("short"))
	r.EnqueueImmediate(make([]byte, 32))
	require.Equal(t, 0, len(r.immediateCh))

	h1 := make([]byte, 20)
	h1[0] = 0x11
	h2 := make([]byte, 20)
	h2[0] = 0x22
	r.EnqueueImmediate(h1)
	r.EnqueueImmediate(h2)
	require.Equal(t, 2, len(r.immediateCh))

	// Wire deterministic in-memory scraper hooks and test RunImmediate deduplication
	// + classification (write=false exercises scrape + stats without a DB pool).
	var scrapedCount int
	r.admit = func(_ context.Context, h [][]byte, use func(pgx.Tx, [][]byte) error) error { return use(nil, h) }
	r.scraper.scrape = func(_ context.Context, _ string, hashes []infohash.T) ([]scrapeItem, error) {
		scrapedCount += len(hashes)
		out := make([]scrapeItem, len(hashes))
		for i, h := range hashes {
			if h[0] == 0x11 {
				out[i] = scrapeItem{Seeders: 5, Leechers: 2, Completed: 10}
			} else {
				out[i] = scrapeItem{Seeders: 0, Leechers: 4, Completed: 1}
			}
		}
		return out, nil
	}

	st, err := r.RunImmediate(context.Background(), [][]byte{h1, h1, h2, []byte("bad")}, false)
	require.NoError(t, err)
	require.Equal(t, 2, scrapedCount, "duplicate and non-20-byte hashes must be deduplicated/dropped")
	require.Equal(t, 2, st.Selected)
	require.Equal(t, 1, st.Seeded)
	require.Equal(t, 1, st.LeecherOnly)
	require.Equal(t, 2, st.Positive)
	require.Equal(t, 1, st.RespondedTrackers)
}

func TestRunnerEnqueueImmediateDisabledNoop(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.Enabled = false
	r := NewRunner(cfg, nil, NewMetrics(), nil, zap.NewNop().Sugar())
	h := make([]byte, 20)
	h[0] = 0xaa
	r.EnqueueImmediate(h)
	require.Equal(t, 0, len(r.immediateCh))
}
