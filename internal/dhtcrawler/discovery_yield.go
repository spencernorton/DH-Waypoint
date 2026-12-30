package dhtcrawler

import (
	"hash/maphash"
	"net/netip"
	"sort"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/telemetry/dualemit"
)

const (
	maxTrackedPeers         = 8192
	sampleCooldownBase      = 30 * time.Second
	sampleCooldownMax       = 10 * time.Minute
	sampleWindowMinEvents   = 20
	sampleWindowMaxEvents   = 200
	sampleHighTimeoutRatio  = 0.35
	sampleLowTimeoutRatio   = 0.20
	minAdaptiveSampleBatch  = 12
	defaultMetaInfoParallel = 2
)

type peerScoreEntry struct {
	successes        int32
	failures         int32
	consecutiveFails int32
	cooldownUntil    time.Time
	lastSeen         time.Time
}

func (e peerScoreEntry) score() int {
	// Positive score rewards proven-good peers; consecutive failures penalize
	// dead/firewalled endpoints so reliable peers are always tried first.
	return int(e.successes)*3 - int(e.failures) - int(e.consecutiveFails)*4
}

// discoveryController coordinates adaptive sample_infohashes pacing, per-peer
// reliability scoring, and per-stage discovery yield metrics.
type discoveryController struct {
	probeSeed    maphash.Seed
	failedDirect [4096]failedAnnounce
	mu           sync.Mutex
	peers        map[netip.Addr]*peerScoreEntry
	nodes        map[netip.Addr]*peerScoreEntry
	nowFn        func() time.Time
	yieldVec     *dualemit.CounterVec

	// Sliding window for sample_infohashes AIMD pacing.
	sampleOK       int
	sampleErr      int
	currentBatchSz int
}

func newDiscoveryYieldMetric() *dualemit.CounterVec {
	return dualemit.NewCounterVec(prometheus.CounterOpts{
		Namespace: "dh_waypoint",
		Subsystem: "dht_crawler",
		Name:      "discovery_stage_total",
		Help:      "Discovery pipeline yield counts by stage and outcome.",
	}, []string{"stage", "outcome"})
}

func newDiscoveryController(yieldVec *dualemit.CounterVec) *discoveryController {
	return &discoveryController{
		probeSeed: maphash.MakeSeed(),
		peers:     make(map[netip.Addr]*peerScoreEntry, 512),
		nodes:     make(map[netip.Addr]*peerScoreEntry, 512),
		nowFn:     time.Now,
		yieldVec:  yieldVec,
	}
}

func (d *discoveryController) now() time.Time {
	if d != nil && d.nowFn != nil {
		return d.nowFn()
	}
	return time.Now()
}

func (d *discoveryController) observe(stage, outcome string, n int) {
	if d == nil || d.yieldVec == nil || n <= 0 {
		return
	}
	d.yieldVec.WithLabelValues(stage, outcome).Add(float64(n))
}

func pruneScoreMap(m map[netip.Addr]*peerScoreEntry, now time.Time) {
	if len(m) < maxTrackedPeers {
		return
	}
	cutoff := now.Add(-20 * time.Minute)
	for k, v := range m {
		if v.lastSeen.Before(cutoff) {
			delete(m, k)
		}
	}
	if len(m) >= maxTrackedPeers {
		dropped := 0
		for k := range m {
			delete(m, k)
			dropped++
			if dropped >= maxTrackedPeers/4 {
				break
			}
		}
	}
}

// SampleBatchSize returns the AIMD-adjusted batch size for outbound
// sample_infohashes queries based on recent timeout ratio.
func (d *discoveryController) SampleBatchSize(base int) int {
	if base <= 0 {
		return 0
	}
	if d == nil {
		return base
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.currentBatchSz <= 0 || d.currentBatchSz > base {
		d.currentBatchSz = base
	}
	return d.currentBatchSz
}

// ShouldSkipSampleNode reports whether a DHT node IP is currently in timeout
// cooldown after repeated sample_infohashes failures.
func (d *discoveryController) ShouldSkipSampleNode(addr netip.AddrPort) bool {
	if d == nil || !addr.IsValid() {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	ent := d.nodes[addr.Addr().Unmap()]
	if ent == nil {
		return false
	}
	return d.now().Before(ent.cooldownUntil)
}

// RecordSampleOutcome updates both per-node reliability/cooldown and the global
// sample_infohashes AIMD pacing controller.
func (d *discoveryController) RecordSampleOutcome(addr netip.AddrPort, ok bool, baseBatch int) {
	if d == nil {
		return
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()

	if addr.IsValid() {
		ip := addr.Addr().Unmap()
		pruneScoreMap(d.nodes, now)
		ent := d.nodes[ip]
		if ent == nil {
			ent = &peerScoreEntry{}
			d.nodes[ip] = ent
		}
		ent.lastSeen = now
		if ok {
			ent.successes++
			ent.consecutiveFails = 0
			ent.cooldownUntil = time.Time{}
		} else {
			ent.failures++
			ent.consecutiveFails++
			shift := min(int(ent.consecutiveFails)-1, 5)
			backoff := min(sampleCooldownMax, sampleCooldownBase<<shift)
			ent.cooldownUntil = now.Add(backoff)
		}
	}

	if ok {
		d.sampleOK++
	} else {
		d.sampleErr++
	}
	total := d.sampleOK + d.sampleErr
	if d.currentBatchSz <= 0 && baseBatch > 0 {
		d.currentBatchSz = baseBatch
	}
	if baseBatch > 0 && total >= sampleWindowMinEvents {
		errRatio := float64(d.sampleErr) / float64(total)
		floor := min(baseBatch, minAdaptiveSampleBatch)
		switch {
		case errRatio > sampleHighTimeoutRatio:
			d.currentBatchSz = max(floor, (d.currentBatchSz*3)/4)
		case errRatio < sampleLowTimeoutRatio:
			d.currentBatchSz = min(baseBatch, d.currentBatchSz+4)
		}
		if total >= sampleWindowMaxEvents {
			// Decay window by half to stay responsive to changing network health.
			d.sampleOK /= 2
			d.sampleErr /= 2
		}
	}
}

func (d *discoveryController) RecordMetaOutcome(addr netip.AddrPort, ok bool) {
	if d == nil || !addr.IsValid() {
		return
	}
	now := d.now()
	ip := addr.Addr().Unmap()
	d.mu.Lock()
	defer d.mu.Unlock()
	pruneScoreMap(d.peers, now)
	ent := d.peers[ip]
	if ent == nil {
		ent = &peerScoreEntry{}
		d.peers[ip] = ent
	}
	ent.lastSeen = now
	if ok {
		ent.successes++
		ent.consecutiveFails = 0
	} else {
		ent.failures++
		ent.consecutiveFails++
	}
}

// OrderPeers deduplicates peers, preserves first-seen order on ties, ranks
// proven-reliable peer IPs ahead of failing ones, and caps at maxPeers.
func (d *discoveryController) OrderPeers(peers []netip.AddrPort, maxPeers int) []netip.AddrPort {
	if len(peers) == 0 || maxPeers <= 0 {
		return nil
	}
	seen := make(map[netip.AddrPort]struct{}, min(len(peers), maxPeers*2))
	dedup := make([]netip.AddrPort, 0, min(len(peers), maxPeers*2))
	for _, p := range peers {
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		dedup = append(dedup, p)
	}
	if d != nil && len(dedup) > 1 {
		scores := make([]int, len(dedup))
		d.mu.Lock()
		for i, p := range dedup {
			if ent := d.peers[p.Addr().Unmap()]; ent != nil {
				scores[i] = ent.score()
			}
		}
		d.mu.Unlock()

		idxs := make([]int, len(dedup))
		for i := range idxs {
			idxs[i] = i
		}
		sort.SliceStable(idxs, func(i, j int) bool {
			return scores[idxs[i]] > scores[idxs[j]]
		})
		ordered := make([]netip.AddrPort, len(dedup))
		for i, idx := range idxs {
			ordered[i] = dedup[idx]
		}
		dedup = ordered
	}
	if len(dedup) > maxPeers {
		dedup = dedup[:maxPeers]
	}
	return dedup
}

// Keep only process-random fingerprints of the last failed direct announce
// per slot. Collisions evict samples. This never changes a discovery decision.
type failedAnnounce struct {
	key   uint64
	peer  uint64
	until int64
}

func (d *discoveryController) directOutcome(hash protocol.ID, peer netip.AddrPort, now time.Time) {
	if d == nil || d.yieldVec == nil {
		return
	}
	key := maphash.Comparable(d.probeSeed, hash)
	d.mu.Lock()
	defer d.mu.Unlock()
	slot := &d.failedDirect[key%uint64(len(d.failedDirect))]
	if peer.IsValid() {
		*slot = failedAnnounce{key, maphash.Comparable(d.probeSeed, peer), now.Add(5 * time.Minute).Unix()}
	} else if slot.key == key {
		*slot = failedAnnounce{}
	}
}

func (d *discoveryController) observeDuplicateAnnounce(hash protocol.ID, peer netip.AddrPort, now time.Time) {
	if d == nil || d.yieldVec == nil || !peer.IsValid() {
		return
	}
	key := maphash.Comparable(d.probeSeed, hash)
	d.mu.Lock()
	sample := d.failedDirect[key%uint64(len(d.failedDirect))]
	d.mu.Unlock()
	if sample.key != key || sample.until <= now.Unix() {
		return
	}
	outcome := "different_endpoint"
	if sample.peer == maphash.Comparable(d.probeSeed, peer) {
		outcome = "same_endpoint"
	}
	d.observe("duplicate_after_direct_failure", outcome, 1)
}
