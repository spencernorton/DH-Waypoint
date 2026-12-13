package seeds

import (
	"math"
	"sort"
	"sync"
	"time"
)

// SwarmState is the four-way liveness classification for a tracker scrape outcome.
// Unlike Class() (which groups seeded and leecher-only under "positive"),
// SwarmState distinguishes healthy seeded swarms from leecher-only swarms that
// have no complete copy online.
type SwarmState string

const (
	StateSeeded      SwarmState = "seeded"
	StateLeecherOnly SwarmState = "leecher_only"
	StateInactive    SwarmState = "inactive"
	StateUnknown     SwarmState = "unknown"
)

// State returns the fine-grained swarm classification:
//   - seeded: at least one complete seeder observed
//   - leecher_only: zero seeders, at least one active leecher
//   - inactive: tracker knows the hash (completed > 0) but reports 0/0 active peers
//   - unknown: no tracker in the pool reported knowledge of the hash
func (o ScrapeOutcome) State() SwarmState {
	switch {
	case o.Seeders > 0:
		return StateSeeded
	case o.Leechers > 0:
		return StateLeecherOnly
	case o.TrackerKnown:
		return StateInactive
	default:
		return StateUnknown
	}
}

const (
	authoritativeHalfLife = 12 * time.Hour
	estimatedHalfLife     = 4 * time.Hour
	estimatedMaxConf      = 0.65
)

// ObservationConfidence returns a [0, 1] confidence score for a swarm count
// observation based on its age, tracker quorum coverage, and whether the source
// is authoritative (BEP-15 tracker scrape) or estimated (BEP-33 DHT bloom).
func ObservationConfidence(age time.Duration, respondedTrackers, configuredTrackers int, authoritative bool) float64 {
	if age < 0 {
		age = 0
	}
	halfLife := estimatedHalfLife
	if authoritative {
		halfLife = authoritativeHalfLife
	}
	decay := math.Exp(-math.Ln2 * (age.Seconds() / halfLife.Seconds()))

	var base float64
	if authoritative {
		quorum := max(1, min(2, configuredTrackers))
		coverage := 1.0
		if configuredTrackers > 0 {
			coverage = math.Min(1.0, float64(max(0, respondedTrackers))/float64(quorum))
		}
		base = 0.5 + 0.5*coverage
	} else {
		base = estimatedMaxConf
	}
	score := base * decay
	if score < 0 {
		return 0
	}
	if score > 1 {
		return 1
	}
	return score
}

// Confidence scores this scrape outcome at the given observation age against
// the configured tracker pool size.
func (o ScrapeOutcome) Confidence(age time.Duration, configuredTrackers int) float64 {
	return ObservationConfidence(age, o.RespondedTrackers, configuredTrackers, o.TrackerKnown)
}

const (
	slowTrackerThreshold = 2 * time.Second
	baseTrackerCooldown  = 2 * time.Minute
	maxTrackerCooldown   = 1 * time.Hour
)

type trackerStats struct {
	emaRTT           time.Duration
	consecutiveFails int
	cooldownUntil    time.Time
	lastSuccess      time.Time
	totalOK          int64
	totalErr         int64
}

// trackerHealthRegistry tracks per-tracker RTT and failure streaks across
// scrape waves so responsive trackers are never queued behind slow or dead ones.
type trackerHealthRegistry struct {
	mu    sync.Mutex
	byURL map[string]*trackerStats
	nowFn func() time.Time
}

func newTrackerHealthRegistry() *trackerHealthRegistry {
	return &trackerHealthRegistry{
		byURL: make(map[string]*trackerStats),
		nowFn: time.Now,
	}
}

func (r *trackerHealthRegistry) now() time.Time {
	if r != nil && r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

func (r *trackerHealthRegistry) entryLocked(url string) *trackerStats {
	if r.byURL == nil {
		r.byURL = make(map[string]*trackerStats)
	}
	st := r.byURL[url]
	if st == nil {
		st = &trackerStats{}
		r.byURL[url] = st
	}
	return st
}

func (r *trackerHealthRegistry) RecordSuccess(url string, rtt time.Duration) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.entryLocked(url)
	st.consecutiveFails = 0
	st.cooldownUntil = time.Time{}
	st.lastSuccess = r.now()
	st.totalOK++
	if rtt > 0 {
		if st.emaRTT == 0 {
			st.emaRTT = rtt
		} else {
			st.emaRTT = time.Duration(0.7*float64(st.emaRTT) + 0.3*float64(rtt))
		}
	}
}

func (r *trackerHealthRegistry) RecordFailure(url string, enableCooldown bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.entryLocked(url)
	st.consecutiveFails++
	st.totalErr++
	if enableCooldown {
		shift := min(st.consecutiveFails-1, 6)
		backoff := baseTrackerCooldown << shift
		if backoff > maxTrackerCooldown {
			backoff = maxTrackerCooldown
		}
		st.cooldownUntil = r.now().Add(backoff)
	}
}

// IsSlow reports whether a tracker has historically been slow or recently
// failed, so it should be isolated to the slow-tracker lane.
func (r *trackerHealthRegistry) IsSlow(url string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.byURL[url]
	if st == nil {
		return false
	}
	return st.consecutiveFails > 0 || st.emaRTT > slowTrackerThreshold
}

// SelectActive filters out trackers in adaptive cooldown while guaranteeing at
// least minQuorum trackers remain eligible so a degraded pool never stalls
// quorum recovery. Returned URLs are ordered fastest-first (lowest EMA RTT).
func (r *trackerHealthRegistry) SelectActive(urls []string, minQuorum int, enableCooldown bool) []string {
	if r == nil || len(urls) == 0 {
		return append([]string(nil), urls...)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()

	type candidate struct {
		url           string
		origIdx       int
		emaRTT        time.Duration
		fails         int
		cooldownUntil time.Time
		inCooldown    bool
	}
	cands := make([]candidate, 0, len(urls))
	activeCount := 0
	for i, u := range urls {
		st := r.byURL[u]
		c := candidate{url: u, origIdx: i}
		if st != nil {
			c.emaRTT = st.emaRTT
			c.fails = st.consecutiveFails
			c.cooldownUntil = st.cooldownUntil
			if enableCooldown && now.Before(st.cooldownUntil) {
				c.inCooldown = true
			}
		}
		if !c.inCooldown {
			activeCount++
		}
		cands = append(cands, c)
	}

	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].inCooldown != cands[j].inCooldown {
			return !cands[i].inCooldown
		}
		if cands[i].inCooldown {
			return cands[i].cooldownUntil.Before(cands[j].cooldownUntil)
		}
		if cands[i].fails != cands[j].fails {
			return cands[i].fails < cands[j].fails
		}
		if cands[i].emaRTT != cands[j].emaRTT {
			// Unknown RTT (0) sorts after measured fast trackers (< threshold)
			// and before measured slow trackers (>= threshold).
			ri, rj := cands[i].emaRTT, cands[j].emaRTT
			if ri == 0 {
				ri = slowTrackerThreshold / 2
			}
			if rj == 0 {
				rj = slowTrackerThreshold / 2
			}
			if ri != rj {
				return ri < rj
			}
		}
		return cands[i].origIdx < cands[j].origIdx
	})

	keep := activeCount
	if minQuorum > keep {
		keep = min(minQuorum, len(cands))
	}
	out := make([]string, 0, keep)
	for i := 0; i < keep; i++ {
		out = append(out, cands[i].url)
	}
	return out
}
