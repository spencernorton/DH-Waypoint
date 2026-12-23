package seeds

import (
	"slices"
	"testing"
	"time"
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
	if active := reg.SelectActive(urls, 2, true); len(active) != 4 {
		t.Fatalf("a single failure must not rest a tracker: %v", active)
	}
	reg.RecordFailure("udp://dead:2", true)

	active := reg.SelectActive(urls, 2, true)
	if len(active) != 3 {
		t.Fatalf("active len = %d, want 3 (dead tracker cooled down): %v", len(active), active)
	}
	if active[0] != "udp://fast:3" || active[1] != "udp://med:4" || active[2] != "udp://slow:1" {
		t.Fatalf("unexpected fastest-first order: %v", active)
	}

	// Even if all trackers fail, minQuorum trackers remain eligible so the pool recovers.
	for _, u := range slices.Concat(urls, urls) {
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
