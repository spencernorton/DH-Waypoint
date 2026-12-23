package seeds

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/anacrolix/torrent/types/infohash"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestMergeResult_MaxAcrossTrackers(t *testing.T) {
	o := &ScrapeOutcome{}

	// Tracker A: modest live swarm.
	mergeResult(o, "udp://a", 5, 2, 10)
	// Tracker B: bigger seeder count — should win seeders + BestTracker.
	mergeResult(o, "udp://b", 12, 1, 40)
	// Tracker C: more leechers than either, fewer seeders.
	mergeResult(o, "udp://c", 3, 9, 5)

	if !o.TrackerKnown {
		t.Fatal("expected TrackerKnown")
	}
	if o.Seeders != 12 {
		t.Errorf("seeders = %d, want 12 (max)", o.Seeders)
	}
	if o.Leechers != 9 {
		t.Errorf("leechers = %d, want 9 (max)", o.Leechers)
	}
	if o.Completed != 40 {
		t.Errorf("completed = %d, want 40 (max)", o.Completed)
	}
	if o.BestTracker != "udp://b" {
		t.Errorf("best tracker = %q, want udp://b (max seeders)", o.BestTracker)
	}
	if o.Class() != "positive" {
		t.Errorf("class = %q, want positive", o.Class())
	}
}

func TestMergeResult_AllZeroIgnored(t *testing.T) {
	o := &ScrapeOutcome{}
	// A tracker that returns all zeros does not know the hash.
	mergeResult(o, "udp://a", 0, 0, 0)
	if o.TrackerKnown {
		t.Error("all-zero result must not mark TrackerKnown")
	}
	if o.Class() != "unknown" {
		t.Errorf("class = %q, want unknown", o.Class())
	}
}

func TestMergeResult_KnownZero(t *testing.T) {
	o := &ScrapeOutcome{}
	// Completed>0 with no current peers = a tracker knows the hash but the
	// swarm is dead. This is a real zero, distinct from unknown.
	mergeResult(o, "udp://a", 0, 0, 17)
	if !o.TrackerKnown {
		t.Fatal("completed>0 must mark TrackerKnown")
	}
	if o.Positive() {
		t.Error("no seeders/leechers must not be Positive")
	}
	if o.Class() != "known_zero" {
		t.Errorf("class = %q, want known_zero", o.Class())
	}
}

func TestScrapeOutcome_Positive(t *testing.T) {
	cases := []struct {
		name string
		o    ScrapeOutcome
		want bool
	}{
		{"seeders only", ScrapeOutcome{Seeders: 3}, true},
		{"leechers only", ScrapeOutcome{Leechers: 1}, true},
		{"completed only", ScrapeOutcome{TrackerKnown: true, Completed: 9}, false},
		{"empty", ScrapeOutcome{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.o.Positive(); got != c.want {
				t.Errorf("Positive() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestDefaultConfig_TrackerPoolNonEmpty(t *testing.T) {
	cfg := NewDefaultConfig()
	if len(cfg.TrackerUrls) == 0 {
		t.Fatal("default tracker pool must be non-empty")
	}
	if cfg.Enabled || cfg.EnableWrite {
		t.Error("defaults must be opt-in (Enabled=false, EnableWrite=false)")
	}
	if cfg.MaxHashesPerPacket > 74 {
		t.Errorf("MaxHashesPerPacket = %d, must stay <= 74 (BEP-15 packet limit)", cfg.MaxHashesPerPacket)
	}
}

// Regression: exodus.desync.com never answered a scrape in production
// measurement (0 ok / 42 err across 41 cycles) yet stayed in the default
// pool, spending a slice of every cycle's UDP budget on a guaranteed
// negative. The default pool must not re-admit it, and every entry must
// stay a well-formed udp announce URL.
func TestDefaultTrackerUrlsExcludeDeadTrackers(t *testing.T) {
	for _, raw := range DefaultTrackerUrls() {
		if strings.Contains(raw, "exodus.desync.com") {
			t.Errorf("default tracker pool re-admits dead tracker %q", raw)
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "udp" || u.Host == "" {
			t.Errorf("default tracker %q is not a well-formed udp announce URL: %v", raw, err)
		}
	}
}

// openRunner builds a runner whose admission lets every hash through without a
// database, for tests of the tracker side.
func openRunner(cfg Config) *Runner {
	r := NewRunner(cfg, nil, nil, nil, zap.NewNop().Sugar())
	r.admit = func(_ context.Context, h [][]byte, use func(pgx.Tx, [][]byte) error) error { return use(nil, h) }
	return r
}

func testHashes(n int) [][]byte {
	hashes := make([][]byte, n)
	for i := range hashes {
		hashes[i] = make([]byte, 20)
		hashes[i][0] = byte(i + 1)
	}
	return hashes
}

func trackerConfig(names ...string) Config {
	cfg := NewDefaultConfig()
	cfg.MaxHashesPerPacket = 1
	cfg.PerTrackerInterval = 0
	cfg.TrackerUrls = nil
	for _, n := range names {
		cfg.TrackerUrls = append(cfg.TrackerUrls, "udp://"+n+".invalid:80")
	}
	return cfg
}

func TestScrapeChunkRetransmitsOnceAndMergesEveryTracker(t *testing.T) {
	s := NewScraper(trackerConfig("lossy", "slow", "fast"), nil, zap.NewNop().Sugar())
	var lossyCalls atomic.Int32
	fastAnswered := make(chan struct{})
	s.scrape = func(_ context.Context, url string, _ []infohash.T) ([]scrapeItem, error) {
		switch url {
		case "udp://lossy.invalid:80":
			if lossyCalls.Add(1) == 1 {
				return nil, errors.New("udp timeout")
			}
			return []scrapeItem{{Seeders: 7, Completed: 3}}, nil
		case "udp://slow.invalid:80":
			<-fastAnswered // a slow tracker never holds up the others
			return []scrapeItem{{Leechers: 9}}, nil
		default:
			close(fastAnswered)
			return []scrapeItem{{Seeders: 4, Leechers: 2}}, nil
		}
	}
	pool, err := s.open(context.Background())
	require.NoError(t, err)
	defer pool.close()
	h := testHashes(1)
	out, answered := pool.scrapeChunk(context.Background(), h)
	require.ElementsMatch(t, s.cfg.TrackerUrls, answered)
	require.Equal(t, int32(2), lossyCalls.Load(), "one drop, one retransmit")
	require.Equal(t, ScrapeOutcome{TrackerKnown: true, Seeders: 7, Leechers: 9, Completed: 3, BestTracker: "udp://lossy.invalid:80", RespondedTrackers: 3}, *out[string(h[0])])
}

func TestTrackerIsDroppedOnlyAfterConsecutiveSilence(t *testing.T) {
	s := NewScraper(trackerConfig("t"), nil, zap.NewNop().Sugar())
	answer := false
	s.scrape = func(context.Context, string, []infohash.T) ([]scrapeItem, error) {
		if answer {
			return []scrapeItem{{Seeders: 1}}, nil
		}
		return nil, errors.New("udp timeout")
	}
	pool, err := s.open(context.Background())
	require.NoError(t, err)
	defer pool.close()
	ask := func(n int) {
		for range n {
			pool.scrapeChunk(context.Background(), testHashes(1))
		}
	}
	ask(maxConsecutiveChunkFails - 1)
	answer = true
	ask(1)
	answer = false
	ask(maxConsecutiveChunkFails - 1)
	require.True(t, pool.live(), "an answer resets the streak")
	ask(1)
	require.False(t, pool.live())
	n, down := pool.responded()
	require.Equal(t, 1, n)
	require.True(t, down)
}

func TestRefreshReportsRespondingTrackersAndOffline(t *testing.T) {
	refresh := func(r *Runner, n int) (Stats, error) {
		return r.scrapeAndPersist(context.Background(), testHashes(n), false, false)
	}
	t.Run("silent pool", func(t *testing.T) {
		r := openRunner(trackerConfig("a", "b", "c"))
		var calls atomic.Int32
		r.scraper.scrape = func(context.Context, string, []infohash.T) ([]scrapeItem, error) {
			calls.Add(1)
			return nil, errors.New("udp timeout")
		}
		r.cfg.Concurrency = 1
		st, err := refresh(r, 30)
		require.ErrorIs(t, err, ErrAllTrackersUnreachable)
		require.Zero(t, st.RespondedTrackers)
		require.Zero(t, st.Unknown, "nobody answering is not an observation")
		require.Equal(t, int32(3*maxConsecutiveChunkFails*(chunkScrapeRetries+1)), calls.Load(), "the batch stops once every tracker is dropped")
	})
	t.Run("failed preflight takes no admission locks", func(t *testing.T) {
		r := openRunner(trackerConfig("a", "b"))
		r.scraper.preflight = func(context.Context, string) error { return errors.New("dns lookup failed") }
		r.admit = func(context.Context, [][]byte, func(pgx.Tx, [][]byte) error) error {
			t.Fatal("admission reached without a tracker")
			return nil
		}
		_, err := refresh(r, 20)
		require.ErrorIs(t, err, ErrAllTrackersUnreachable)
	})
	t.Run("unreachable network is not retried", func(t *testing.T) {
		r := openRunner(trackerConfig("a"))
		r.cfg.Concurrency = 1
		var calls atomic.Int32
		r.scraper.scrape = func(context.Context, string, []infohash.T) ([]scrapeItem, error) {
			calls.Add(1)
			return nil, syscall.ENETUNREACH
		}
		_, err := refresh(r, 5)
		require.ErrorIs(t, err, ErrAllTrackersUnreachable)
		require.Equal(t, int32(1), calls.Load())
	})
	t.Run("all-zero answers still count as reachable", func(t *testing.T) {
		r := openRunner(trackerConfig("a", "b", "c"))
		r.scraper.scrape = func(_ context.Context, url string, chunk []infohash.T) ([]scrapeItem, error) {
			if url == "udp://b.invalid:80" {
				return make([]scrapeItem, len(chunk)), nil
			}
			return nil, errors.New("down")
		}
		st, err := refresh(r, 3)
		require.NoError(t, err)
		require.Equal(t, 1, st.RespondedTrackers)
		require.Equal(t, 3, st.Unknown)
	})
	t.Run("denying every hash is not an outage", func(t *testing.T) {
		r := openRunner(trackerConfig("a", "b"))
		r.scraper.preflight = func(_ context.Context, url string) error {
			if url == "udp://a.invalid:80" {
				return errors.New("flaky dns")
			}
			return nil
		}
		r.admit = func(_ context.Context, _ [][]byte, use func(pgx.Tx, [][]byte) error) error { return use(nil, nil) }
		r.scraper.scrape = func(context.Context, string, []infohash.T) ([]scrapeItem, error) {
			t.Error("denied hash was sent")
			return nil, nil
		}
		st, err := refresh(r, 2)
		require.NoError(t, err)
		require.Equal(t, 2, st.Denied)
	})
	t.Run("cancelled before the network", func(t *testing.T) {
		r := openRunner(trackerConfig("a"))
		r.scraper.scrape = func(context.Context, string, []infohash.T) ([]scrapeItem, error) {
			t.Error("cancelled refresh sent a packet")
			return nil, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := r.scrapeAndPersist(ctx, testHashes(1), false, false)
		require.ErrorIs(t, err, context.Canceled)
	})
}

// A batch smaller than the drop limit must still count against a tracker that
// never answers, or it would never rest and every new release would wait for it.
func TestSmallBatchCountsSilentTracker(t *testing.T) {
	r := openRunner(trackerConfig("a", "dead"))
	r.scraper.scrape = func(_ context.Context, url string, chunk []infohash.T) ([]scrapeItem, error) {
		if url == "udp://a.invalid:80" {
			return make([]scrapeItem, len(chunk)), nil
		}
		return nil, errors.New("udp timeout")
	}
	_, err := r.scrapeAndPersist(context.Background(), testHashes(1), false, false)
	require.NoError(t, err)
	require.Zero(t, r.scraper.health.byURL["udp://a.invalid:80"].consecutiveFails)
	require.Equal(t, 1, r.scraper.health.byURL["udp://dead.invalid:80"].consecutiveFails)
}

// When hardly anyone answers, the network on this side is down. Resting the
// trackers for that would leave the next refresh with too few of them.
func TestOutageRestsNoTracker(t *testing.T) {
	r := openRunner(trackerConfig("a", "b", "c"))
	r.scraper.scrape = func(context.Context, string, []infohash.T) ([]scrapeItem, error) {
		return nil, errors.New("udp timeout")
	}
	for range 2 {
		_, err := r.scrapeAndPersist(context.Background(), testHashes(1), false, false)
		require.ErrorIs(t, err, ErrAllTrackersUnreachable)
		r.scraper.preflight = func(context.Context, string) error { return errors.New("no such host") }
	}
	r.scraper.preflight = nil
	r.scraper.scrape = func(_ context.Context, url string, chunk []infohash.T) ([]scrapeItem, error) {
		if url == "udp://a.invalid:80" {
			return make([]scrapeItem, len(chunk)), nil
		}
		return nil, errors.New("udp timeout")
	}
	_, err := r.scrapeAndPersist(context.Background(), testHashes(1), false, false)
	require.NoError(t, err)
	for url, st := range r.scraper.health.byURL {
		require.Zero(t, st.consecutiveFails, url)
	}
}

func TestLockConflictRetriesPacketAtTheEnd(t *testing.T) {
	r := openRunner(trackerConfig("a"))
	r.cfg.Concurrency = 1
	r.scraper.scrape = func(_ context.Context, _ string, chunk []infohash.T) ([]scrapeItem, error) {
		return make([]scrapeItem, len(chunk)), nil
	}
	var order []byte
	busy := map[byte]int{1: 1, 2: 5} // hash 1 is free by the second try, hash 2 is not
	r.admit = func(_ context.Context, h [][]byte, use func(pgx.Tx, [][]byte) error) error {
		order = append(order, h[0][0])
		if busy[h[0][0]]--; busy[h[0][0]] >= 0 {
			return &pgconn.PgError{Code: "55P03"}
		}
		return use(nil, h)
	}
	st, err := r.scrapeAndPersist(context.Background(), testHashes(3), false, false)
	require.NoError(t, err)
	require.Equal(t, []byte{1, 2, 3, 1, 2}, order)
	require.Equal(t, 2, st.Unknown)
	require.Equal(t, 1, st.Skipped)
}

func TestRefreshPacesPacketsOutsideAdmission(t *testing.T) {
	const interval = 60 * time.Millisecond
	cfg := trackerConfig("a", "b")
	cfg.Concurrency = 2
	cfg.PerTrackerInterval = interval
	r := openRunner(cfg)
	var mu sync.Mutex
	last := map[string]time.Time{}
	var inFlight, maxInFlight atomic.Int32
	var entered sync.Map
	r.admit = func(_ context.Context, h [][]byte, use func(pgx.Tx, [][]byte) error) error {
		maxInFlight.Store(max(maxInFlight.Load(), inFlight.Add(1)))
		defer inFlight.Add(-1)
		entered.Store(h[0][0], time.Now())
		return use(nil, h)
	}
	r.scraper.scrape = func(_ context.Context, url string, chunk []infohash.T) ([]scrapeItem, error) {
		now := time.Now()
		at, _ := entered.Load(chunk[0][0])
		if held := now.Sub(at.(time.Time)); held > interval/2 {
			t.Errorf("packet waited %s while its rows were locked", held)
		}
		mu.Lock()
		if prev, ok := last[url]; ok && now.Sub(prev) < interval-5*time.Millisecond {
			t.Errorf("%s got packets %s apart", url, now.Sub(prev))
		}
		last[url] = now
		mu.Unlock()
		time.Sleep(3 * interval / 2) // long enough for two packets to overlap
		return []scrapeItem{{Seeders: 1}}, nil
	}
	st, err := r.scrapeAndPersist(context.Background(), testHashes(5), false, false)
	require.NoError(t, err)
	require.Equal(t, 5, st.Seeded)
	require.Equal(t, int32(2), maxInFlight.Load(), "Concurrency bounds the packets in flight")
}

func TestSplitChunksKeepsEveryHashAndSpreadsNeighbours(t *testing.T) {
	for _, n := range []int{1, 7, 70, 71, 199, 2000} {
		hashes := make([][]byte, n)
		for i := range hashes {
			hashes[i] = []byte{byte(i >> 8), byte(i)}
		}
		position := map[string]int{}
		chunks := splitChunks(hashes, 7)
		for i, chunk := range chunks {
			require.LessOrEqual(t, len(chunk), 7)
			for _, h := range chunk {
				require.NotContains(t, position, string(h))
				position[string(h)] = i
			}
		}
		require.Len(t, position, n)
		if n == 2000 {
			for i := 1; i < n; i++ {
				gap := position[string(hashes[i])] - position[string(hashes[i-1])]
				require.Greater(t, max(gap, -gap), 4, "neighbours %d and %d commit back to back", i-1, i)
			}
		}
	}
}

func TestQuorumMet(t *testing.T) {
	cases := []struct {
		responded, configured int
		want                  bool
	}{
		{0, 0, false},
		{0, 1, false},
		{1, 1, true},
		{0, 3, false},
		{1, 3, false},
		{2, 3, true},
		{3, 3, true},
		{1, 9, false},
		{2, 9, true},
	}
	for _, tc := range cases {
		if got := quorumMet(tc.responded, tc.configured); got != tc.want {
			t.Errorf("quorumMet(%d, %d) = %v, want %v", tc.responded, tc.configured, got, tc.want)
		}
	}
}

// udpServer answers each packet with reply's result; nil leaves it unanswered.
func udpServer(t *testing.T, reply func(req []byte) []byte) string {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			if out := reply(buf[:n]); out != nil {
				_, _ = conn.WriteTo(out, from)
			}
		}
	}()
	return conn.LocalAddr().String()
}

// A tracker is looked up once per batch, and a lost query does not cost its answers.
func TestNetworkTrackerSurvivesLostLookupAndAsksOnce(t *testing.T) {
	be := binary.BigEndian
	var queries atomic.Int32
	dns := udpServer(t, func(q []byte) []byte {
		if queries.Add(1) <= 2 {
			return nil // the first A and AAAA queries are lost
		}
		end := 12 + bytes.IndexByte(q[12:], 0) + 5 // header, name, type and class
		out := append([]byte{q[0], q[1], 0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0}, q[12:end]...)
		if be.Uint16(q[end-4:]) == 1 { // A record
			out[7] = 1
			out = append(out, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 127, 0, 0, 1)
		}
		return out
	})
	_, port, err := net.SplitHostPort(udpServer(t, func(q []byte) []byte {
		if be.Uint32(q[8:]) == 0 { // connect: action, transaction, connection id
			return append(append(make([]byte, 4), q[12:16]...), 0, 0, 0, 0, 0, 0, 0, 1)
		}
		out := append([]byte{0, 0, 0, 2}, q[12:16]...)
		for range (len(q) - 16) / 20 {
			out = append(out, 0, 0, 0, 5, 0, 0, 0, 7, 0, 0, 0, 3) // seeders, completed, leechers
		}
		return out
	}))
	require.NoError(t, err)

	s := NewScraper(Config{ScrapeTimeout: 3 * time.Second}, nil, zap.NewNop().Sugar())
	s.resolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "udp4", dns)
	}}
	c, err := s.connect(context.Background(), "udp://tracker.test:"+port+"/announce")
	require.NoError(t, err)
	defer c.close()
	asked := queries.Load()
	for range 3 {
		got, err := c.scrape(context.Background(), make([]infohash.T, 2))
		require.NoError(t, err)
		require.Equal(t, []scrapeItem{{Seeders: 5, Leechers: 3, Completed: 7}, {Seeders: 5, Leechers: 3, Completed: 7}}, got)
	}
	require.Equal(t, asked, queries.Load(), "a packet must not cost another lookup")
}
