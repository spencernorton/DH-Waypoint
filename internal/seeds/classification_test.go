package seeds

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent/types/infohash"
	"go.uber.org/zap"
)

func TestSwarmStateAndConfidence(t *testing.T) {
	cases := []struct {
		name  string
		o     ScrapeOutcome
		state SwarmState
		class string
	}{
		{"seeded", ScrapeOutcome{TrackerKnown: true, Seeders: 4, Leechers: 2}, StateSeeded, "positive"},
		{"leecher_only", ScrapeOutcome{TrackerKnown: true, Seeders: 0, Leechers: 7}, StateLeecherOnly, "positive"},
		{"inactive", ScrapeOutcome{TrackerKnown: true, Completed: 15}, StateInactive, "known_zero"},
		{"unknown", ScrapeOutcome{}, StateUnknown, "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.o.State(); got != tc.state {
				t.Fatalf("State() = %q, want %q", got, tc.state)
			}
			if got := tc.o.Class(); got != tc.class {
				t.Fatalf("Class() = %q, want %q", got, tc.class)
			}
		})
	}

	freshAuth := ObservationConfidence(0, 2, 4, true)
	halfAuth := ObservationConfidence(12*time.Hour, 2, 4, true)
	staleAuth := ObservationConfidence(48*time.Hour, 2, 4, true)
	freshEst := ObservationConfidence(0, 0, 4, false)
	singleTrackerAuth := ObservationConfidence(0, 1, 4, true)

	if freshAuth != 1.0 {
		t.Fatalf("fresh full-quorum authoritative confidence = %v, want 1.0", freshAuth)
	}
	if halfAuth < 0.49 || halfAuth > 0.51 {
		t.Fatalf("12h half-life confidence = %v, want ~0.5", halfAuth)
	}
	if staleAuth >= halfAuth {
		t.Fatalf("48h confidence (%v) must be strictly lower than 12h (%v)", staleAuth, halfAuth)
	}
	if freshEst >= freshAuth || freshEst > 0.66 {
		t.Fatalf("DHT estimate confidence (%v) must stay capped below authoritative (%v)", freshEst, freshAuth)
	}
	if singleTrackerAuth >= freshAuth {
		t.Fatalf("single-tracker confidence (%v) must be lower than full-quorum (%v)", singleTrackerAuth, freshAuth)
	}
}

func TestTrackerHealthRegistryCooldownAndFastestFirst(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	reg := newTrackerHealthRegistry()
	reg.nowFn = func() time.Time { return now }

	urls := []string{"udp://slow:1", "udp://dead:2", "udp://fast:3", "udp://med:4"}
	reg.RecordSuccess("udp://slow:1", 3*time.Second)
	reg.RecordSuccess("udp://fast:3", 40*time.Millisecond)
	reg.RecordSuccess("udp://med:4", 200*time.Millisecond)
	reg.RecordFailure("udp://dead:2", true)

	if !reg.IsSlow("udp://slow:1") {
		t.Fatal("3s tracker must be classified slow")
	}
	if reg.IsSlow("udp://fast:3") {
		t.Fatal("40ms tracker must be classified responsive")
	}

	active := reg.SelectActive(urls, 2, true)
	if len(active) != 3 {
		t.Fatalf("active len = %d, want 3 (dead tracker cooled down): %v", len(active), active)
	}
	if active[0] != "udp://fast:3" || active[1] != "udp://med:4" || active[2] != "udp://slow:1" {
		t.Fatalf("unexpected fastest-first order: %v", active)
	}

	// Even if all trackers fail, minQuorum trackers remain eligible so the pool recovers.
	for _, u := range urls {
		reg.RecordFailure(u, true)
	}
	quorumActive := reg.SelectActive(urls, 2, true)
	if len(quorumActive) != 2 {
		t.Fatalf("quorum floor len = %d, want 2: %v", len(quorumActive), quorumActive)
	}

	// After cooldown expires, all trackers return to rotation.
	now = now.Add(2 * time.Hour)
	recovered := reg.SelectActive(urls, 2, true)
	if len(recovered) != 4 {
		t.Fatalf("recovered len = %d, want 4", len(recovered))
	}
}

func TestScrapeBatchIncrementalPersistsWavesAndIsolatesSlowTrackers(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.Concurrency = 2
	cfg.MaxHashesPerPacket = 2
	cfg.PerTrackerInterval = 25 * time.Millisecond
	cfg.TrackerUrls = []string{"udp://fast:1", "udp://slow:2", "udp://dead:3"}

	sc := NewScraper(cfg, nil, zap.NewNop().Sugar())
	sc.health.RecordSuccess("udp://fast:1", 20*time.Millisecond)
	sc.health.RecordSuccess("udp://slow:2", 4*time.Second)

	var deadCalls atomic.Int32
	var active atomic.Int32
	var maxActive atomic.Int32
	var fastDoneBeforeSlow atomic.Bool
	var lastFastAt sync.Map
	var crossWaveGapOK atomic.Bool
	crossWaveGapOK.Store(true)
	slowGate := make(chan struct{})
	var closeOnce sync.Once

	sc.scrape = func(ctx context.Context, trackerURL string, chunk []infohash.T) ([]scrapeItem, error) {
		cur := active.Add(1)
		defer active.Add(-1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		switch trackerURL {
		case "udp://dead:3":
			deadCalls.Add(1)
			return nil, errors.New("timeout")
		case "udp://fast:1":
			now := time.Now()
			if prev, loaded := lastFastAt.Swap(trackerURL, now); loaded {
				if now.Sub(prev.(time.Time)) < 15*time.Millisecond {
					crossWaveGapOK.Store(false)
				}
			}
			items := make([]scrapeItem, len(chunk))
			for i := range items {
				items[i] = scrapeItem{Seeders: 10, Leechers: 2, Completed: 50}
			}
			fastDoneBeforeSlow.Store(true)
			closeOnce.Do(func() { close(slowGate) })
			return items, nil
		default: // udp://slow:2
			<-slowGate
			items := make([]scrapeItem, len(chunk))
			for i := range items {
				items[i] = scrapeItem{Seeders: 3, Leechers: 9, Completed: 20}
			}
			return items, nil
		}
	}

	hashes := make([][]byte, 6)
	for i := range hashes {
		h := make([]byte, 20)
		binary.BigEndian.PutUint32(h[16:], uint32(i+1))
		hashes[i] = h
	}

	var admitPacedBeforeEntry atomic.Bool
	admitPacedBeforeEntry.Store(true)

	var waves [][]int
	res, err := sc.ScrapeBatchIncremental(context.Background(), hashes, 2, func(waveHashes [][]byte, waveRes BatchResult) error {
		waves = append(waves, []int{len(waveHashes), waveRes.RespondedTrackers})
		return nil
	})
	if err != nil {
		t.Fatalf("ScrapeBatchIncremental err = %v", err)
	}
	if len(waves) != 3 {
		t.Fatalf("waves persisted = %d, want 3: %v", len(waves), waves)
	}
	if !fastDoneBeforeSlow.Load() {
		t.Fatal("fast lane must not block behind slow lane")
	}
	if got := maxActive.Load(); got > int32(cfg.Concurrency) {
		t.Fatalf("max concurrent tracker scrapes = %d, exceeds cfg.Concurrency=%d", got, cfg.Concurrency)
	}
	if !crossWaveGapOK.Load() {
		t.Fatal("cross-wave packets violated PerTrackerInterval pacing")
	}
	// Dedicated scheduler-immune check: with 1 tracker and 2 waves, pacing sleep
	// MUST finish BEFORE admit is entered (so admitEntry - prevFinish >= 15ms).
	scSingle := NewScraper(Config{
		Concurrency:        1,
		MaxHashesPerPacket: 2,
		PerTrackerInterval: 25 * time.Millisecond,
		TrackerUrls:        []string{"udp://fast:1"},
	}, nil, zap.NewNop().Sugar())
	var prevDone time.Time
	var gapChecked int
	scSingle.admit = func(_ context.Context, h [][]byte, fn func([][]byte) error) error {
		if !prevDone.IsZero() {
			gapChecked++
			if gap := time.Since(prevDone); gap < 15*time.Millisecond {
				admitPacedBeforeEntry.Store(false)
			}
		}
		err := fn(h)
		prevDone = time.Now()
		return err
	}
	scSingle.scrape = func(_ context.Context, _ string, chunk []infohash.T) ([]scrapeItem, error) {
		items := make([]scrapeItem, len(chunk))
		for i := range items {
			items[i] = scrapeItem{Seeders: 1}
		}
		return items, nil
	}
	if _, err := scSingle.ScrapeBatchIncremental(context.Background(), hashes[:4], 2, nil); err != nil {
		t.Fatalf("single-tracker pacing check err = %v", err)
	}
	if gapChecked == 0 || !admitPacedBeforeEntry.Load() {
		t.Fatal("PerTrackerInterval pacing sleep must execute BEFORE entering packet admission lock")
	}
	// Dead tracker failed wave 0 (1 chunk * 2 attempts = 2 calls) and must be pruned for waves 1 & 2.
	if got := deadCalls.Load(); got != 2 {
		t.Fatalf("dead tracker calls = %d, want 2 (pruned after wave 0)", got)
	}
	if res.RespondedTrackers != 2 {
		t.Fatalf("RespondedTrackers = %d, want 2", res.RespondedTrackers)
	}
	for _, h := range hashes {
		o := res.Outcomes[string(h)]
		if o == nil || o.Seeders != 10 || o.Leechers != 9 {
			t.Fatalf("unexpected outcome for hash: %+v", o)
		}
	}
}

func TestScrapeBatchIncrementalConcurrencyOneSerializesFastBeforeSlow(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.Concurrency = 1
	cfg.MaxHashesPerPacket = 4
	cfg.PerTrackerInterval = 0
	cfg.TrackerUrls = []string{"udp://slow:1", "udp://fast:2"}

	sc := NewScraper(cfg, nil, zap.NewNop().Sugar())
	sc.health.RecordSuccess("udp://slow:1", 4*time.Second)
	sc.health.RecordSuccess("udp://fast:2", 20*time.Millisecond)

	var active, maxActive atomic.Int32
	var orderMu sync.Mutex
	var order []string
	sc.scrape = func(ctx context.Context, trackerURL string, chunk []infohash.T) ([]scrapeItem, error) {
		cur := active.Add(1)
		defer active.Add(-1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		orderMu.Lock()
		order = append(order, trackerURL)
		orderMu.Unlock()
		time.Sleep(5 * time.Millisecond)
		items := make([]scrapeItem, len(chunk))
		for i := range items {
			items[i] = scrapeItem{Seeders: 5, Leechers: 1}
		}
		return items, nil
	}

	h := make([]byte, 20)
	h[19] = 1
	res, err := sc.ScrapeBatchIncremental(context.Background(), [][]byte{h}, 4, nil)
	if err != nil {
		t.Fatalf("ScrapeBatchIncremental err = %v", err)
	}
	if maxActive.Load() != 1 {
		t.Fatalf("maxActive = %d, want 1 when Concurrency=1", maxActive.Load())
	}
	if len(order) != 2 || order[0] != "udp://fast:2" || order[1] != "udp://slow:1" {
		t.Fatalf("unexpected tracker order with Concurrency=1: %v", order)
	}
	if res.RespondedTrackers != 2 {
		t.Fatalf("RespondedTrackers = %d, want 2", res.RespondedTrackers)
	}
}
