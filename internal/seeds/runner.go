package seeds

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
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
	Skipped           int // hashes left for the next lap because another writer held their rows
	RespondedTrackers int // distinct trackers that returned >=1 valid scrape response
	Positive          int // live swarm found (seeders/leechers > 0)
	Seeded            int // healthy seeded swarm found (seeders > 0)
	LeecherOnly       int // active leechers with zero seeders (seeders == 0 && leechers > 0)
	KnownZero         int // a tracker knows the hash but the swarm is dead (inactive)
	Unknown           int // no tracker in the pool knows the hash
	WavesPersisted    int // packets' worth of results committed during this cycle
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
	// admit is Store.withAdmission; tests wrap it.
	admit func(context.Context, [][]byte, func(pgx.Tx, [][]byte) error) error
}

// NewRunner builds a Runner. metrics may be nil (metric updates are guarded);
// livenessRec may be nil (scrape evidence is then not fed into the liveness
// ladder — CLI contexts).
func NewRunner(cfg Config, pool lazy.Lazy[*pgxpool.Pool], metrics *Metrics, livenessRec LivenessRecorder, logger *zap.SugaredLogger, names ...*namepolicy.Policy) *Runner {
	store := NewStore(pool, names...)
	return &Runner{
		cfg:         cfg,
		store:       store,
		scraper:     NewScraper(cfg, metrics, logger),
		metrics:     metrics,
		liveness:    livenessRec,
		logger:      logger,
		immediateCh: make(chan [20]byte, immediateQueueCapacity),
		admit:       store.withAdmission,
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

// WithCSAMBlocklist attaches the CSAM blocklist manager so BEP-15 UDP tracker
// scrapes refuse any blocklisted v1, v2, or wire-ID infohash.
func (r *Runner) WithCSAMBlocklist(mgr csamblocklist.Manager) *Runner {
	if r != nil && r.store != nil {
		r.store.csam = mgr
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

// RunBatch runs one select→scrape→(persist) cycle over up to BatchSize stale
// hashes. Each packet's worth of hashes commits on its own, so fresh counts
// reach PostgreSQL and DH-TMS within seconds. When write is false it scrapes
// and classifies but persists nothing (dry-run).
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
	st, err = r.scrapeAndPersist(ctx, hashes, write, true)
	if errors.Is(err, ErrAllTrackersUnreachable) {
		r.store.rewind()
	}
	return st, err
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

// pagePasses spreads neighbouring hashes over the batch. They usually share a
// page in hash-ordered tables, and rewriting one row of a page at a time lets
// PostgreSQL reuse the space the previous commit freed.
const pagePasses = 8

// splitChunks deals hashes into packets of at most size, in processing order.
func splitChunks(hashes [][]byte, size int) [][][]byte {
	n := (len(hashes) + size - 1) / size
	out := make([][][]byte, 0, n)
	for pass := range pagePasses {
		for first := pass; first < n; first += pagePasses {
			chunk := make([][]byte, 0, size)
			for i := first; i < len(hashes); i += n {
				chunk = append(chunk, hashes[i])
			}
			out = append(out, chunk)
		}
	}
	return out
}

func (r *Runner) scrapeAndPersist(ctx context.Context, hashes [][]byte, write bool, updateBatchConfidence bool) (Stats, error) {
	st := Stats{Selected: len(hashes)}
	if len(hashes) == 0 {
		return st, nil
	}
	if r.metrics != nil {
		r.metrics.hashesSelected.Add(float64(len(hashes)))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pool, err := r.scraper.open(ctx)
	if err != nil {
		r.incErr("scrape")
		return st, err
	}
	defer pool.close()

	size := r.cfg.MaxHashesPerPacket
	if size <= 0 {
		size = 70
	}
	var (
		mu         sync.Mutex
		wg         sync.WaitGroup
		firstErr   error
		confidence float64
		started    time.Time
	)
	slots := make(chan struct{}, max(1, r.cfg.Concurrency))
	chunks := splitChunks(hashes, size)
	// The walk has moved past these hashes, so a packet skipped because another
	// writer held one of its rows gets a second try at the end of the batch.
	for range 2 {
		var skipped [][][]byte
		for _, chunk := range chunks {
			slots <- struct{}{}
			// Wait out the packet interval here, before any row is locked.
			if sleepUntil(ctx, started.Add(r.cfg.PerTrackerInterval)) != nil || !pool.live() {
				<-slots
				break
			}
			started = time.Now()
			wg.Go(func() {
				defer func() { <-slots }()
				c, conf, err := r.refreshChunk(ctx, pool, chunk, write)
				mu.Lock()
				defer mu.Unlock()
				if isLockConflict(err) {
					r.incErr("admission")
					r.logger.Debugw("seeds: packet skipped on a lock conflict", "err", err)
					skipped = append(skipped, chunk)
					return
				}
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
					cancel()
					return
				}
				st.add(c)
				confidence += conf
			})
		}
		wg.Wait()
		chunks = skipped
	}
	for _, chunk := range chunks {
		st.Skipped += len(chunk)
	}

	if st.SourcesUpserted+st.SourcesCleared+st.DenormSynced > 0 && r.waker != nil {
		r.waker.Wake()
	}
	if n := st.Positive + st.KnownZero + st.Unknown; n > 0 {
		st.MeanConfidence = confidence / float64(n)
		if updateBatchConfidence && r.metrics != nil {
			r.metrics.batchConfidence.Set(st.MeanConfidence)
		}
	}
	responded, down := pool.responded()
	st.RespondedTrackers = responded
	switch {
	case firstErr != nil:
		r.incErr("persist")
		return st, firstErr
	case ctx.Err() != nil:
		return st, ctx.Err()
	case down:
		r.incErr("scrape")
		return st, ErrAllTrackersUnreachable
	}
	return st, nil
}

// isLockConflict matches lock_not_available and deadlock_detected.
func isLockConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "55P03" || pgErr.Code == "40P01")
}

// refreshChunk asks the pool about one packet of hashes and stores the answers
// in the same transaction that admitted them: the facts that allowed the packet
// out still hold when its results are written. It returns the sum of the
// observation confidences next to the counts.
func (r *Runner) refreshChunk(ctx context.Context, pool *trackerPool, chunk [][]byte, write bool) (st Stats, confidence float64, err error) {
	err = r.admit(ctx, chunk, func(tx pgx.Tx, allowed [][]byte) error {
		st.Denied = len(chunk) - len(allowed)
		if len(allowed) == 0 {
			return nil
		}
		outcomes, answered := pool.scrapeChunk(ctx, allowed)
		if len(answered) == 0 {
			return ctx.Err() // no observation: count and write nothing
		}
		configured := len(r.cfg.TrackerUrls)
		for _, h := range allowed {
			o := outcomes[string(h)]
			confidence += o.Confidence(0, configured)
			switch o.State() {
			case StateSeeded:
				st.Seeded++
			case StateLeecherOnly:
				st.LeecherOnly++
			case StateInactive:
				st.KnownZero++
			default:
				st.Unknown++
			}
		}
		st.Positive = st.Seeded + st.LeecherOnly
		if !write {
			return nil
		}
		silent := slices.DeleteFunc(slices.Clone(r.cfg.TrackerUrls), func(u string) bool { return slices.Contains(answered, u) })
		var e error
		if st.SourcesUpserted, st.SourcesCleared, e = persist(ctx, tx, allowed, outcomes, configured, silent); e != nil {
			return e
		}
		ct, e := tx.Exec(ctx, swarm.SyncCountsSQL, allowed)
		if e != nil {
			return e
		}
		st.DenormSynced = int(ct.RowsAffected())
		if r.liveness != nil {
			now := time.Now()
			positives, zeros := partitionLivenessEvidence(allowed, outcomes)
			revived, e := r.liveness.MarkAliveBatchTx(ctx, tx, positives, now, liveness.AliveSourceTrackerScrape)
			if e != nil {
				return e
			}
			suspects, e := r.liveness.RecordSuspectBatchTx(ctx, tx, zeros, now)
			if e != nil {
				return e
			}
			st.LivenessRevived, st.LivenessSuspect = int(revived), int(suspects)
		}
		st.WavesPersisted = 1
		return nil
	})
	if err != nil {
		return Stats{}, 0, err
	}
	if m := r.metrics; m != nil {
		m.positiveTotal.Add(float64(st.Positive))
		m.seededTotal.Add(float64(st.Seeded))
		m.leecherOnlyTotal.Add(float64(st.LeecherOnly))
		m.knownZeroTotal.Add(float64(st.KnownZero))
		m.unknownTotal.Add(float64(st.Unknown))
		m.wavesPersisted.Add(float64(st.WavesPersisted))
		m.sourcesUpserted.Add(float64(st.SourcesUpserted))
		m.sourcesCleared.Add(float64(st.SourcesCleared))
		m.denormSynced.Add(float64(st.DenormSynced))
		m.livenessRevived.Add(float64(st.LivenessRevived))
		m.livenessSuspect.Add(float64(st.LivenessSuspect))
	}
	return st, confidence, nil
}

// add folds one committed packet into the cycle totals.
func (s *Stats) add(c Stats) {
	s.Denied += c.Denied
	s.Positive += c.Positive
	s.Seeded += c.Seeded
	s.LeecherOnly += c.LeecherOnly
	s.KnownZero += c.KnownZero
	s.Unknown += c.Unknown
	s.WavesPersisted += c.WavesPersisted
	s.SourcesUpserted += c.SourcesUpserted
	s.SourcesCleared += c.SourcesCleared
	s.DenormSynced += c.DenormSynced
	s.LivenessRevived += c.LivenessRevived
	s.LivenessSuspect += c.LivenessSuspect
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
