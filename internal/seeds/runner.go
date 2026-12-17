package seeds

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/swarm"
	"github.com/spencernorton/DH-Waypoint/internal/evidence/liveness"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"go.uber.org/zap"
)

const immediateQueueCapacity = 2048

// LivenessRecorder is the slice of *liveness.Store the runner feeds scrape
// evidence into. nil disables the hook entirely (CLI dry-runs, tests).
type LivenessRecorder interface {
	MarkAliveBatchTx(ctx context.Context, tx pgx.Tx, infoHashes [][]byte, observedAt time.Time, source string) (int64, error)
	RecordSuspectBatchTx(ctx context.Context, tx pgx.Tx, infoHashes [][]byte, observedAt time.Time) (int64, error)
}

// Stats summarizes one RunBatch: how the scraped hashes classified and how many
// surfacing rows changed.
type Stats struct {
	Selected          int
	Denied            int // selected public hashes withheld by a later source check
	RespondedTrackers int // distinct trackers that returned >=1 valid scrape response
	Positive          int // live swarm found (seeders/leechers > 0)
	Seeded            int // healthy seeded swarm found (seeders > 0)
	LeecherOnly       int // active leechers with zero seeders (seeders == 0 && leechers > 0)
	KnownZero         int // a tracker knows the hash but the swarm is dead (inactive)
	Unknown           int // no tracker in the pool knows the hash
	WavesPersisted    int // incremental waves committed during this cycle
	SourcesUpserted   int // authoritative 'tracker' source rows written
	SourcesCleared    int // stale 'tracker' source rows removed
	DenormSynced      int // torrent_contents rows whose seeders/leechers were refreshed
	LivenessRevived   int // suspect/dead liveness rows flipped alive by a positive scrape
	LivenessSuspect   int // suspect observations recorded from authoritative zeros
	MeanConfidence    float64
}

// quorumMet reports whether enough distinct trackers responded this cycle to
// authorize clearing previously recorded tracker source rows for hashes that
// came back unknown. Requiring at least min(2, configured) prevents a single
// degraded tracker from wiping valid seeders found by other trackers in the pool.
func quorumMet(responded, configured int) bool {
	if configured <= 0 {
		return false
	}
	return responded >= min(2, configured)
}

// Runner is the shared select→scrape→persist engine used by both the periodic
// worker and the refresh-seeds CLI command.
type Runner struct {
	cfg         Config
	store       *Store
	scraper     *Scraper
	metrics     *Metrics
	liveness    LivenessRecorder
	waker       *dhtms.SyncWaker
	logger      *zap.SugaredLogger
	immediateCh chan [20]byte
	// persistChunk caps the hashes committed per write transaction. Each one
	// holds the admission SHARE lock on label_evidence, which stalls every
	// evidence writer until it commits.
	persistChunk int
	// waveSize caps how many hashes are scraped before incrementally
	// persisting results to PostgreSQL. Zero uses max(3*MaxHashesPerPacket, 140).
	waveSize int
}

// NewRunner builds a Runner. metrics may be nil (metric updates are guarded);
// livenessRec may be nil (scrape evidence is then not fed into the liveness
// ladder — CLI contexts).
func NewRunner(cfg Config, pool lazy.Lazy[*pgxpool.Pool], metrics *Metrics, livenessRec LivenessRecorder, logger *zap.SugaredLogger, names ...*namepolicy.Policy) *Runner {
	store := NewStore(pool, names...)
	scraper := NewScraper(cfg, metrics, logger)
	scraper.admit = func(ctx context.Context, hashes [][]byte, use func([][]byte) error) error {
		return store.withAdmission(ctx, hashes, false, func(_ pgx.Tx, allowed [][]byte) error { return use(allowed) })
	}
	return &Runner{
		cfg:          cfg,
		store:        store,
		scraper:      scraper,
		metrics:      metrics,
		liveness:     livenessRec,
		logger:       logger,
		immediateCh:  make(chan [20]byte, immediateQueueCapacity),
		persistChunk: 50,
	}
}

// WithSyncWaker attaches an optional DH-TMS sync waker so committed seed
// updates reach the live search index immediately after persistence.
func (r *Runner) WithSyncWaker(w *dhtms.SyncWaker) *Runner {
	if r != nil {
		r.waker = w
	}
	return r
}

// EnqueueImmediate schedules a newly admitted 20-byte v1 info-hash for
// fast-lane tracker scraping ahead of the periodic background batch. Non-blocking;
// drops cleanly if the bounded queue is saturated so admission never stalls.
func (r *Runner) EnqueueImmediate(hash []byte) {
	if r == nil || !r.cfg.Enabled || len(hash) != 20 || r.immediateCh == nil {
		return
	}
	var key [20]byte
	copy(key[:], hash)
	select {
	case r.immediateCh <- key:
		if r.metrics != nil {
			r.metrics.immediateQueued.Inc()
		}
	default:
		if r.metrics != nil {
			r.metrics.immediateDropped.Inc()
		}
	}
}

// RecordSearchDemand enqueues recently searched hashes for priority refresh on
// the next cycle so user-facing results keep fresh, high-confidence counts.
func (r *Runner) RecordSearchDemand(hashes [][]byte) {
	if r == nil || r.store == nil {
		return
	}
	r.store.RecordSearchDemand(hashes)
}

func (r *Runner) effectiveWaveSize(total int) int {
	ws := r.waveSize
	if ws <= 0 {
		pkt := r.cfg.MaxHashesPerPacket
		if pkt <= 0 {
			pkt = 70
		}
		ws = max(pkt*3, 140)
	}
	if total > 0 && ws > total {
		ws = total
	}
	return max(1, ws)
}

// RunBatch runs one select→scrape→(persist) cycle over up to BatchSize stale
// hashes. Results are scraped and persisted incrementally in waves so fresh
// seed/leech counts reach PostgreSQL and DH-TMS within seconds instead of
// waiting for the entire batch across the slowest tracker. When write is false
// it scrapes and classifies but persists nothing (dry-run).
func (r *Runner) RunBatch(ctx context.Context, write bool) (Stats, error) {
	var st Stats

	hashes, err := r.store.SelectStale(ctx, r.cfg.MinRescrapeAge, r.cfg.BatchSize)
	if err != nil {
		r.incErr("select")
		return st, err
	}
	if len(hashes) == 0 {
		return st, nil
	}
	return r.scrapeAndPersist(ctx, hashes, write, true)
}

// RunImmediate scrapes and persists a small fast-lane batch of newly admitted
// hashes using the same admission, quorum, persistence, and liveness rules as
// RunBatch, without touching the periodic batchConfidence gauge.
func (r *Runner) RunImmediate(ctx context.Context, hashes [][]byte, write bool) (Stats, error) {
	if len(hashes) == 0 {
		return Stats{}, nil
	}
	seen := make(map[string]struct{}, len(hashes))
	dedup := make([][]byte, 0, len(hashes))
	for _, h := range hashes {
		if len(h) != 20 {
			continue
		}
		if _, ok := seen[string(h)]; ok {
			continue
		}
		seen[string(h)] = struct{}{}
		dedup = append(dedup, h)
	}
	if len(dedup) == 0 {
		return Stats{}, nil
	}
	st, err := r.scrapeAndPersist(ctx, dedup, write, false)
	if err == nil && r.metrics != nil {
		r.metrics.immediateScraped.Add(float64(len(dedup)))
	}
	return st, err
}

func (r *Runner) scrapeAndPersist(ctx context.Context, hashes [][]byte, write bool, updateBatchConfidence bool) (Stats, error) {
	var st Stats
	if len(hashes) == 0 {
		return st, nil
	}
	st.Selected = len(hashes)
	if r.metrics != nil {
		r.metrics.hashesSelected.Add(float64(len(hashes)))
	}

	configuredTrackers := len(r.cfg.TrackerUrls)
	persistErr := false
	var confSum float64
	var confCount int
	onWave := func(waveHashes [][]byte, waveRes BatchResult) error {
		outcomes := waveRes.Outcomes
		admitted := make([][]byte, 0, len(waveHashes))
		var wPos, wSeeded, wLeechOnly, wZero, wUnk int
		for _, h := range waveHashes {
			o := outcomes[string(h)]
			if o == nil {
				st.Denied++
				continue
			}
			admitted = append(admitted, h)
			confSum += o.Confidence(0, configuredTrackers)
			confCount++
			switch o.State() {
			case StateSeeded:
				wPos++
				wSeeded++
			case StateLeecherOnly:
				wPos++
				wLeechOnly++
			case StateInactive:
				wZero++
			default:
				wUnk++
			}
		}
		// Offline circuit breaker: never persist or clear when zero trackers
		// answered an attempted wave.
		if len(admitted) > 0 && configuredTrackers > 0 && waveRes.RespondedTrackers == 0 {
			return ErrAllTrackersUnreachable
		}
		st.Positive += wPos
		st.Seeded += wSeeded
		st.LeecherOnly += wLeechOnly
		st.KnownZero += wZero
		st.Unknown += wUnk
		if r.metrics != nil {
			r.metrics.positiveTotal.Add(float64(wPos))
			r.metrics.seededTotal.Add(float64(wSeeded))
			r.metrics.leecherOnlyTotal.Add(float64(wLeechOnly))
			r.metrics.knownZeroTotal.Add(float64(wZero))
			r.metrics.unknownTotal.Add(float64(wUnk))
		}
		if !write || len(admitted) == 0 {
			return nil
		}

		// Recheck and commit each chunk's seed ledger, source projection, derived
		// counts and existing liveness observations together.
		now := time.Now()
		waveMutated := false
		for start := 0; start < len(admitted); start += r.persistChunk {
			chunk := admitted[start:min(start+r.persistChunk, len(admitted))]
			var c Stats
			err := r.store.withAdmission(ctx, chunk, true, func(tx pgx.Tx, allowed [][]byte) error {
				c.Denied = len(chunk) - len(allowed)
				var e error
				c.SourcesUpserted, c.SourcesCleared, e = persist(ctx, tx, allowed, outcomes, configuredTrackers)
				if e != nil {
					return e
				}
				ct, e := tx.Exec(ctx, swarm.SyncCountsSQL, allowed)
				if e != nil {
					return e
				}
				c.DenormSynced = int(ct.RowsAffected())
				if r.liveness != nil {
					positives, zeros := partitionLivenessEvidence(allowed, outcomes)
					revived, e := r.liveness.MarkAliveBatchTx(ctx, tx, positives, now, liveness.AliveSourceTrackerScrape)
					if e != nil {
						return e
					}
					c.LivenessRevived = int(revived)
					suspects, e := r.liveness.RecordSuspectBatchTx(ctx, tx, zeros, now)
					if e != nil {
						return e
					}
					c.LivenessSuspect = int(suspects)
				}
				return nil
			})
			if err != nil {
				persistErr = true
				return err
			}
			if c.SourcesUpserted > 0 || c.SourcesCleared > 0 || c.DenormSynced > 0 {
				waveMutated = true
			}
			st.Denied += c.Denied
			st.SourcesUpserted += c.SourcesUpserted
			st.SourcesCleared += c.SourcesCleared
			st.DenormSynced += c.DenormSynced
			st.LivenessRevived += c.LivenessRevived
			st.LivenessSuspect += c.LivenessSuspect
			if r.metrics != nil {
				r.metrics.sourcesUpserted.Add(float64(c.SourcesUpserted))
				r.metrics.sourcesCleared.Add(float64(c.SourcesCleared))
				r.metrics.denormSynced.Add(float64(c.DenormSynced))
				r.metrics.livenessRevived.Add(float64(c.LivenessRevived))
				r.metrics.livenessSuspect.Add(float64(c.LivenessSuspect))
			}
		}
		if waveMutated && r.waker != nil {
			r.waker.Wake()
		}
		st.WavesPersisted++
		if r.metrics != nil {
			r.metrics.wavesPersisted.Inc()
		}
		return nil
	}

	res, err := r.scraper.ScrapeBatchIncremental(ctx, hashes, r.effectiveWaveSize(len(hashes)), onWave)
	st.RespondedTrackers = res.RespondedTrackers
	if confCount > 0 {
		st.MeanConfidence = confSum / float64(confCount)
		if updateBatchConfidence && r.metrics != nil {
			r.metrics.batchConfidence.Set(st.MeanConfidence)
		}
	}
	if err != nil {
		if persistErr {
			r.incErr("persist")
		} else if errors.Is(err, ErrAllTrackersUnreachable) {
			r.incErr("scrape")
		} else {
			r.incErr("admission")
		}
		return st, err
	}
	return st, nil
}

// partitionLivenessEvidence routes scrape outcomes to liveness evidence:
// positive swarms (the codebase's own boundary, ScrapeOutcome.Positive():
// seeders OR leechers active — an answering swarm is alive even mid-reseed)
// revive; authoritative zeros record suspect observations; tracker-unknown
// contributes nothing (honest-unknown).
func partitionLivenessEvidence(hashes [][]byte, outcomes map[string]*ScrapeOutcome) (positives, zeros [][]byte) {
	for _, h := range hashes {
		if o := outcomes[string(h)]; o != nil && o.TrackerKnown {
			if o.Positive() {
				positives = append(positives, h)
			} else {
				zeros = append(zeros, h)
			}
		}
	}
	return positives, zeros
}

// UpdateCoverageGauges refreshes the standing coverage gauges from the ledger.
// Best-effort: errors are logged, not returned.
func (r *Runner) UpdateCoverageGauges(ctx context.Context) {
	if r.metrics == nil {
		return
	}
	ledger, known, positive, err := r.store.CoverageCounts(ctx)
	if err != nil {
		r.logger.Warnw("seeds: coverage counts", "err", err)
		return
	}
	r.metrics.ledgerRows.Set(float64(ledger))
	r.metrics.trackerKnown.Set(float64(known))
	r.metrics.positiveRows.Set(float64(positive))
}

func (r *Runner) incErr(stage string) {
	if r.metrics != nil {
		r.metrics.cycleErrors.WithLabelValues(stage).Inc()
	}
}
