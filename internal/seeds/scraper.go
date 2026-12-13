package seeds

import (
	"context"
	"errors"
	"net"
	"net/url"
	"sync"
	"syscall"
	"time"

	"github.com/anacrolix/torrent/tracker"
	"github.com/anacrolix/torrent/types/infohash"
	"go.uber.org/zap"
)

// ErrAllTrackersUnreachable is returned when a scrape batch had at least one
// configured tracker and attempted to reach trackers, but zero distinct
// trackers returned a valid scrape response. Callers must abort persistence
// rather than treating unreachable trackers as unknown swarms.
var ErrAllTrackersUnreachable = errors.New("seeds: all trackers unreachable")

// BatchResult holds the per-hash scrape outcomes for a batch alongside
// tracker-pool liveness metadata used by persistence guards.
type BatchResult struct {
	Outcomes          map[string]*ScrapeOutcome
	RespondedTrackers int
}

// ScrapeOutcome is the aggregated result for one info-hash across the whole
// tracker pool. Seeders/Leechers/Completed are the max seen at any single
// tracker (a hash present on any tracker is found); BestTracker is the tracker
// that reported the max seeders.
type ScrapeOutcome struct {
	TrackerKnown      bool
	Seeders           int32
	Leechers          int32
	Completed         int32
	BestTracker       string
	RespondedTrackers int
}

// Positive reports a live swarm — the authoritative signal we surface. A hash
// that is TrackerKnown but not Positive has reported zero active peers
// (known-zero). This observation alone does not establish swarm death.
// A hash that is not TrackerKnown has unresolved tracker coverage.
func (o ScrapeOutcome) Positive() bool { return o.Seeders > 0 || o.Leechers > 0 }

// Class buckets the outcome for metrics/reporting: "positive" (live swarm),
// "known_zero" (a tracker knows the hash but reports zero active peers), or
// "unknown" (no tracker in the pool established knowledge of it).
func (o ScrapeOutcome) Class() string {
	switch {
	case o.Positive():
		return "positive"
	case o.TrackerKnown:
		return "known_zero"
	default:
		return "unknown"
	}
}

// mergeResult folds one tracker's scrape numbers for a single hash into the
// running cross-pool outcome. Seeders/Leechers/Completed are taken as the max
// across trackers; BestTracker follows the max seeders. A tracker reporting all
// zeros does not know the hash and is ignored.
func mergeResult(o *ScrapeOutcome, trackerURL string, seeders, leechers, completed int32) {
	if seeders <= 0 && leechers <= 0 && completed <= 0 {
		return
	}
	o.TrackerKnown = true
	if seeders > o.Seeders {
		o.Seeders = seeders
		o.BestTracker = trackerURL
	}
	if leechers > o.Leechers {
		o.Leechers = leechers
	}
	if completed > o.Completed {
		o.Completed = completed
	}
}

// Scraper performs BEP-15 UDP tracker scrapes across the configured pool. The
// anacrolix/torrent tracker client owns the wire protocol (connect handshake,
// scrape packet); this type adds chunking, pool fan-out, per-hash max
// aggregation and pacing.
type Scraper struct {
	cfg                  Config
	metrics              *Metrics
	logger               *zap.SugaredLogger
	admit                func(context.Context, [][]byte, func([][]byte) error) error
	scrape               func(context.Context, string, []infohash.T) ([]scrapeItem, error)
	preflight            func(context.Context, string) error
	health               *trackerHealthRegistry
	enableHealthCooldown bool
}

// NewScraper builds a Scraper. metrics may be nil (the CLI path constructs its
// own); per-tracker counters are guarded accordingly.
func NewScraper(cfg Config, metrics *Metrics, logger *zap.SugaredLogger) *Scraper {
	return &Scraper{
		cfg:     cfg,
		metrics: metrics,
		logger:  logger,
		health:  newTrackerHealthRegistry(),
	}
}

func (s *Scraper) healthRegistry() *trackerHealthRegistry {
	return s.health
}

func (s *Scraper) cooldownActive() bool {
	return s.enableHealthCooldown || (s.scrape == nil && s.preflight == nil)
}

// ScrapeBatch scrapes hashes across the tracker pool concurrently and returns
// the best outcome per hash, keyed by the raw 20-byte info_hash string. Every
// admitted input hash gets an entry (unknown outcomes included). Denied hashes
// are omitted, failed admission returns its error, and zero responding trackers
// across an attempted pool returns ErrAllTrackersUnreachable.
func (s *Scraper) ScrapeBatch(ctx context.Context, hashes [][]byte) (map[string]*ScrapeOutcome, error) {
	res, err := s.ScrapeBatchDetailed(ctx, hashes)
	return res.Outcomes, err
}

// ScrapeBatchDetailed runs ScrapeBatch and also reports how many distinct
// trackers returned at least one valid scrape response. Before acquiring any
// per-packet admission locks, live network trackers are preflight-checked for
// DNS/client setup so an offline VPN or broken resolver aborts immediately
// without looping chunks under database locks.
func (s *Scraper) ScrapeBatchDetailed(ctx context.Context, hashes [][]byte) (BatchResult, error) {
	return s.ScrapeBatchIncremental(ctx, hashes, len(hashes), nil)
}

// ScrapeBatchIncremental scrapes hashes in waves of waveSize while reusing a
// single preflighted tracker pool across the batch. Responsive and slow
// trackers run on independent concurrency lanes so degraded trackers never
// starve fast ones, and onWave (when non-nil) is invoked after each wave so
// callers can persist results incrementally instead of waiting for the entire
// batch to finish.
func (s *Scraper) ScrapeBatchIncremental(
	ctx context.Context,
	hashes [][]byte,
	waveSize int,
	onWave func(waveHashes [][]byte, waveRes BatchResult) error,
) (BatchResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	out := make(map[string]*ScrapeOutcome, len(hashes))
	for _, h := range hashes {
		out[string(h)] = &ScrapeOutcome{}
	}
	res := BatchResult{Outcomes: out}

	if err := ctx.Err(); err != nil {
		return res, err
	}
	if len(hashes) == 0 || len(s.cfg.TrackerUrls) == 0 {
		return res, nil
	}

	if waveSize <= 0 || waveSize > len(hashes) {
		waveSize = len(hashes)
	}

	cooldownOn := s.cooldownActive()
	activeURLs := s.cfg.TrackerUrls
	if s.health != nil {
		activeURLs = s.health.SelectActive(s.cfg.TrackerUrls, min(2, len(s.cfg.TrackerUrls)), cooldownOn)
	}

	type preparedTracker struct {
		idx         int
		url         string
		connected   chunkScrapeFunc
		closeClient func()
	}

	// Preflight trackers in parallel ONCE per batch before entering chunk
	// scraping / admission locking. If every configured tracker fails initial
	// DNS/client setup, abort immediately without taking a DB admission lock.
	var prepared []preparedTracker
	if s.preflight != nil || s.scrape == nil {
		var preMu sync.Mutex
		var preWG sync.WaitGroup
		preSem := make(chan struct{}, max(1, s.cfg.Concurrency))
		for trackerIdx, rawURL := range activeURLs {
			select {
			case <-ctx.Done():
				preWG.Wait()
				for _, pt := range prepared {
					if pt.closeClient != nil {
						pt.closeClient()
					}
				}
				return res, ctx.Err()
			case preSem <- struct{}{}:
			}
			preWG.Add(1)
			go func(idx int, trackerURL string) {
				defer preWG.Done()
				defer func() { <-preSem }()
				if s.preflight != nil {
					if err := s.preflight(ctx, trackerURL); err != nil {
						s.trackerResult(trackerURL, "error")
						s.healthRegistry().RecordFailure(trackerURL, cooldownOn)
						s.logger.Debugw("seeds: tracker preflight failed", "tracker", trackerURL, "err", err)
						return
					}
					preMu.Lock()
					prepared = append(prepared, preparedTracker{idx: idx, url: trackerURL})
					preMu.Unlock()
					return
				}
				connected, closeClient, err := s.initNetworkTracker(ctx, trackerURL)
				if err != nil {
					s.trackerResult(trackerURL, "error")
					s.healthRegistry().RecordFailure(trackerURL, cooldownOn)
					s.logger.Debugw("seeds: tracker client init failed", "tracker", trackerURL, "err", err)
					return
				}
				preMu.Lock()
				prepared = append(prepared, preparedTracker{
					idx:         idx,
					url:         trackerURL,
					connected:   connected,
					closeClient: closeClient,
				})
				preMu.Unlock()
			}(trackerIdx, rawURL)
		}
		preWG.Wait()
		defer func() {
			for _, pt := range prepared {
				if pt.closeClient != nil {
					pt.closeClient()
				}
			}
		}()
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if len(prepared) == 0 {
			return res, ErrAllTrackersUnreachable
		}
	} else {
		prepared = make([]preparedTracker, len(activeURLs))
		for idx, rawURL := range activeURLs {
			prepared[idx] = preparedTracker{idx: idx, url: rawURL}
		}
	}

	batchRespondedSet := make(map[string]struct{}, len(prepared))
	batchAttemptedAny := false
	// Drop trackers that never answered wave 0 so later waves don't re-timeout on dead endpoints.
	livePrepared := prepared
	var paceMu sync.Mutex
	lastPacketAt := make(map[string]time.Time, len(prepared))

	for waveStart := 0; waveStart < len(hashes); waveStart += waveSize {
		if err := ctx.Err(); err != nil {
			res.RespondedTrackers = len(batchRespondedSet)
			return res, err
		}
		waveEnd := min(waveStart+waveSize, len(hashes))
		waveHashes := hashes[waveStart:waveEnd]
		waveIhs := make([]infohash.T, len(waveHashes))
		waveOut := make(map[string]*ScrapeOutcome, len(waveHashes))
		for i, h := range waveHashes {
			var t infohash.T
			copy(t[:], h)
			waveIhs[i] = t
			waveOut[string(h)] = &ScrapeOutcome{}
		}

		// Partition responsive vs slow trackers into independent lanes so slow
		// trackers cannot occupy all concurrency slots and stall fast ones.
		var fastLane, slowLane []preparedTracker
		for _, pt := range livePrepared {
			if s.healthRegistry().IsSlow(pt.url) {
				slowLane = append(slowLane, pt)
			} else {
				fastLane = append(fastLane, pt)
			}
		}
		if len(fastLane) == 0 {
			fastLane = slowLane
			slowLane = nil
		}

		var mu sync.Mutex
		var wg sync.WaitGroup
		var admissionErr error
		withheld := make(map[string]bool)
		waveResponded := 0
		waveAttempted := 0
		waveRespondedURLs := make(map[string]bool, len(livePrepared))
		reportAdmissionError := func(err error) {
			mu.Lock()
			if admissionErr == nil {
				admissionErr = err
			}
			mu.Unlock()
			cancel()
		}

		runLane := func(lane []preparedTracker, laneConcurrency int) bool {
			if len(lane) == 0 {
				return true
			}
			sem := make(chan struct{}, max(1, laneConcurrency))
			for _, pt := range lane {
				select {
				case <-ctx.Done():
					return false
				case sem <- struct{}{}:
				}
				wg.Add(1)
				go func(pt preparedTracker) {
					defer wg.Done()
					defer func() { <-sem }()
					scrape := func(ctx context.Context, chunk []infohash.T) ([]scrapeItem, error) {
						t0 := time.Now()
						var items []scrapeItem
						var err error
						if s.scrape != nil {
							items, err = s.scrape(ctx, pt.url, chunk)
						} else {
							cctx, ccancel := context.WithTimeout(ctx, s.cfg.ScrapeTimeout)
							defer ccancel()
							items, err = pt.connected(cctx, chunk)
						}
						if s.cfg.PerTrackerInterval > 0 {
							paceMu.Lock()
							lastPacketAt[pt.url] = time.Now()
							paceMu.Unlock()
						}
						if err == nil {
							s.healthRegistry().RecordSuccess(pt.url, time.Since(t0))
						}
						return items, err
					}
					paceBeforePacket := func(pctx context.Context) error {
						if s.cfg.PerTrackerInterval <= 0 {
							return nil
						}
						paceMu.Lock()
						prev := lastPacketAt[pt.url]
						paceMu.Unlock()
						if prev.IsZero() {
							return nil
						}
						if wait := s.cfg.PerTrackerInterval - time.Since(prev); wait > 0 {
							select {
							case <-pctx.Done():
								return pctx.Err()
							case <-time.After(wait):
							}
						}
						return nil
					}
					responded, attempted := s.scrapeTrackerChunks(ctx, pt.url, waveIhs, waveHashes, waveOut, &mu, scrape, packetAdmission{
						fail:         reportAdmissionError,
						withheld:     withheld,
						chunkOffset:  pt.idx,
						beforePacket: paceBeforePacket,
					})
					if attempted && !responded {
						s.healthRegistry().RecordFailure(pt.url, cooldownOn)
					}
					mu.Lock()
					if attempted {
						waveAttempted++
					}
					if responded {
						waveResponded++
						waveRespondedURLs[pt.url] = true
					}
					mu.Unlock()
				}(pt)
			}
			return true
		}

		totalConc := max(1, s.cfg.Concurrency)
		okFast := true
		if len(slowLane) == 0 {
			okFast = runLane(fastLane, totalConc)
			wg.Wait()
		} else if totalConc == 1 {
			// Honor concurrency=1 strictly while ensuring responsive trackers
			// complete before slow trackers ever run.
			okFast = runLane(fastLane, 1)
			wg.Wait()
			if okFast && admissionErr == nil && ctx.Err() == nil {
				okFast = runLane(slowLane, 1)
				wg.Wait()
			}
		} else {
			// Partition the configured concurrency cap strictly so
			// fastConc + slowConc <= totalConc and DB admission queue budgets
			// are never exceeded.
			slowConc := max(1, totalConc/3)
			fastConc := max(1, totalConc-slowConc)
			var laneWG sync.WaitGroup
			laneWG.Add(1)
			go func() {
				defer laneWG.Done()
				runLane(slowLane, slowConc)
			}()
			okFast = runLane(fastLane, fastConc)
			laneWG.Wait()
			wg.Wait()
		}

		for url := range waveRespondedURLs {
			batchRespondedSet[url] = struct{}{}
		}
		if waveAttempted > 0 {
			batchAttemptedAny = true
		}

		// Merge wave outcomes back into batch output (omitting withheld hashes).
		for _, h := range waveHashes {
			key := string(h)
			if o, ok := waveOut[key]; ok {
				out[key] = o
			} else {
				delete(out, key)
			}
		}

		if !okFast || admissionErr != nil {
			if admissionErr == nil {
				admissionErr = ctx.Err()
			}
			res.RespondedTrackers = len(batchRespondedSet)
			return res, admissionErr
		}
		if err := ctx.Err(); err != nil {
			res.RespondedTrackers = len(batchRespondedSet)
			return res, err
		}
		if waveResponded == 0 && waveAttempted > 0 {
			res.RespondedTrackers = len(batchRespondedSet)
			return res, ErrAllTrackersUnreachable
		}

		if onWave != nil {
			waveRes := BatchResult{
				Outcomes:          waveOut,
				RespondedTrackers: waveResponded,
			}
			if err := onWave(waveHashes, waveRes); err != nil {
				res.RespondedTrackers = len(batchRespondedSet)
				return res, err
			}
		}

		// Prune dead trackers that failed to answer wave 0 so subsequent waves
		// in the same batch don't waste timeout budget on them. Allocate a fresh
		// slice so prepared's backing array (owned by deferred closeClient) stays intact.
		if waveStart == 0 && waveEnd < len(hashes) && len(waveRespondedURLs) > 0 {
			filtered := make([]preparedTracker, 0, len(livePrepared))
			for _, pt := range livePrepared {
				if waveRespondedURLs[pt.url] {
					filtered = append(filtered, pt)
				}
			}
			if len(filtered) > 0 {
				livePrepared = filtered
			}
		}
	}

	res.RespondedTrackers = len(batchRespondedSet)
	if len(batchRespondedSet) == 0 && batchAttemptedAny {
		return res, ErrAllTrackersUnreachable
	}
	return res, nil
}

// initNetworkTracker resolves the tracker's host and initializes the UDP
// tracker client before any database admission locks are acquired.
func (s *Scraper) initNetworkTracker(ctx context.Context, trackerURL string) (chunkScrapeFunc, func(), error) {
	u, err := url.Parse(trackerURL)
	if err != nil {
		return nil, nil, err
	}
	host := u.Hostname()
	if host == "" {
		return nil, nil, errors.New("seeds: empty tracker host")
	}
	if net.ParseIP(host) == nil {
		probeTimeout := 5 * time.Second
		if s.cfg.ScrapeTimeout > 0 && s.cfg.ScrapeTimeout < probeTimeout {
			probeTimeout = s.cfg.ScrapeTimeout
		}
		resolveCtx, resolveCancel := context.WithTimeout(ctx, probeTimeout)
		_, dnsErr := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
		resolveCancel()
		if dnsErr != nil {
			return nil, nil, dnsErr
		}
	}
	cl, err := tracker.NewClient(trackerURL, tracker.NewClientOpts{})
	if err != nil {
		return nil, nil, err
	}
	connected := func(ctx context.Context, chunk []infohash.T) ([]scrapeItem, error) {
		resp, err := cl.Scrape(ctx, chunk)
		if err != nil {
			return nil, err
		}
		items := make([]scrapeItem, len(resp))
		for i := range resp {
			items[i] = scrapeItem{Seeders: resp[i].Seeders, Leechers: resp[i].Leechers, Completed: resp[i].Completed}
		}
		return items, nil
	}
	return connected, func() { _ = cl.Close() }, nil
}

func isImmediateUnreachableErr(err error) bool {
	if err == nil {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	return errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ECONNREFUSED)
}

// A denial is monotonic within one batch. A delayed earlier tracker response
// cannot recreate a withheld hash; a later ordinary batch may recheck it.
type packetAdmission struct {
	fail         func(error)
	withheld     map[string]bool
	chunkOffset  int
	beforePacket func(context.Context) error
}

const (
	// chunkScrapeRetries retransmits a scrape packet that fails before giving
	// up on that chunk. UDP is lossy and public trackers drop packets under
	// sustained load, so a single failure is almost always transient — not a
	// dead tracker.
	chunkScrapeRetries = 1
	// maxConsecutiveChunkFails abandons a tracker that fails this many chunks
	// in a row *after* it has already answered at least one — i.e. it went
	// unresponsive mid-stream (rate-limited) rather than being down.
	maxConsecutiveChunkFails = 4
)

// scrapeItem is the per-infohash numbers taken from a tracker scrape response,
// decoupled from the anacrolix result type so the chunk loop is unit-testable
// without a live network client.
type scrapeItem struct {
	Seeders, Leechers, Completed int32
}

// chunkScrapeFunc scrapes one chunk of infohashes against a single tracker,
// returning per-hash numbers index-aligned with the chunk (a tracker may
// return a shorter prefix).
type chunkScrapeFunc func(ctx context.Context, chunk []infohash.T) ([]scrapeItem, error)

// scrapeTrackerChunks scrapes one tracker over the whole batch in packet-sized
// chunks, merging results into out under mu. It is the network-free core of
// scrapeOneTracker.
//
// Policy (the reason this exists): a scrape that fails is retransmitted
// (chunkScrapeRetries) because UDP loss is normal. A chunk that still fails is
// SKIPPED, not fatal — the old code abandoned the entire tracker on the first
// dropped packet, so with a large batch a single loss ~40 chunks in forfeited
// the remaining thousands of hashes (which were then wrongly stamped
// checked/unknown and locked out for MinRescrapeAge). We only abandon the
// tracker when it never answers a single chunk (down / no scrape support) or
// goes silent for maxConsecutiveChunkFails chunks in a row after answering.
func (s *Scraper) scrapeTrackerChunks(
	ctx context.Context,
	trackerURL string,
	ihs []infohash.T,
	hashes [][]byte,
	out map[string]*ScrapeOutcome,
	mu *sync.Mutex,
	scrape chunkScrapeFunc,
	admissions ...packetAdmission,
) (responded bool, attempted bool) {
	var admission packetAdmission
	if len(admissions) > 0 {
		admission = admissions[0]
	}
	limit := s.cfg.MaxHashesPerPacket
	if limit <= 0 {
		limit = 70
	}

	if len(ihs) == 0 {
		return false, false
	}
	numChunks := (len(ihs) + limit - 1) / limit
	offset := 0
	if admission.chunkOffset > 0 {
		offset = admission.chunkOffset % numChunks
	}
	scrapedAny := false
	attemptedAny := false
	consecutiveFails := 0
	for step := 0; step < numChunks; step++ {
		if ctx.Err() != nil {
			return scrapedAny, attemptedAny
		}
		chunkIdx := (step + offset) % numChunks
		start := chunkIdx * limit
		end := min(start+limit, len(ihs))

		var items []scrapeItem
		var err error
		var admitted [][]byte
		for attempt := 0; attempt <= chunkScrapeRetries; attempt++ {
			if ctx.Err() != nil {
				return scrapedAny, attemptedAny
			}
			// Pace packets BEFORE acquiring database packet-admission locks so
			// row/table locks are never held across PerTrackerInterval sleeps.
			if admission.beforePacket != nil {
				if perr := admission.beforePacket(ctx); perr != nil {
					return scrapedAny, attemptedAny
				}
			}
			call := func(allowed [][]byte) error {
				allowedSet := map[string]bool{}
				for _, h := range allowed {
					allowedSet[string(h)] = true
				}
				mu.Lock()
				for _, h := range hashes[start:end] {
					if !allowedSet[string(h)] {
						if admission.withheld != nil {
							admission.withheld[string(h)] = true
						}
						delete(out, string(h))
					}
				}
				admitted = nil
				filtered := make([]infohash.T, 0, len(allowed))
				for _, h := range allowed {
					if admission.withheld[string(h)] {
						continue
					}
					admitted = append(admitted, h)
					var id infohash.T
					copy(id[:], h)
					filtered = append(filtered, id)
				}
				mu.Unlock()
				if len(filtered) == 0 {
					return nil
				}
				attemptedAny = true
				items, err = scrape(ctx, filtered)
				return err
			}
			if s.admit == nil {
				err = call(hashes[start:end])
			} else {
				// Source locks serialize overlapping hashes across tracker fanout.
				// Allow their bounded queue to drain; each actual network call still
				// has the unchanged ScrapeTimeout, concurrency and retry limits.
				queueBudget := s.cfg.ScrapeTimeout*time.Duration(max(1, s.cfg.Concurrency)+1) + 2*time.Second
				packetCtx, packetCancel := context.WithTimeout(ctx, queueBudget)
				var networkErr error
				gateErr := s.admit(packetCtx, hashes[start:end], func(allowed [][]byte) error { networkErr = call(allowed); return networkErr })
				packetCancel()
				if gateErr != nil && networkErr == nil {
					if admission.fail != nil {
						admission.fail(gateErr)
					}
					return scrapedAny, attemptedAny
				}
				err = networkErr
			}
			if err == nil {
				break
			}
			if !scrapedAny && isImmediateUnreachableErr(err) {
				break
			}
		}

		if err != nil {
			s.trackerResult(trackerURL, "error")
			s.logger.Debugw("seeds: tracker scrape chunk failed", "tracker", trackerURL, "err", err)
			if !scrapedAny {
				// Never answered a single chunk — down or no scrape support.
				return false, attemptedAny
			}
			consecutiveFails++
			if consecutiveFails >= maxConsecutiveChunkFails {
				s.logger.Debugw("seeds: tracker abandoned mid-stream",
					"tracker", trackerURL, "consecutive_fails", consecutiveFails)
				return scrapedAny, attemptedAny
			}
			// Transient loss on this chunk — skip just these hashes and keep
			// going so a dropped packet doesn't forfeit the rest of the batch.
			continue
		}

		if len(admitted) == 0 {
			continue
		}
		consecutiveFails = 0
		scrapedAny = true
		s.trackerResult(trackerURL, "ok")

		mu.Lock()
		for i := 0; i < len(items) && i < len(admitted); i++ {
			it := items[i]
			key := string(admitted[i])
			if admission.withheld[key] {
				continue
			}
			if out[key] == nil {
				out[key] = &ScrapeOutcome{}
			}
			out[key].RespondedTrackers++
			mergeResult(out[key], trackerURL, it.Seeders, it.Leechers, it.Completed)
		}
		mu.Unlock()

		// Pace successive packets to the same tracker when caller didn't supply
		// a cross-wave pre-admission pacer.
		if admission.beforePacket == nil && step+1 < numChunks && s.cfg.PerTrackerInterval > 0 {
			select {
			case <-ctx.Done():
				return scrapedAny, attemptedAny
			case <-time.After(s.cfg.PerTrackerInterval):
			}
		}
	}
	return scrapedAny, attemptedAny
}

func (s *Scraper) trackerResult(trackerURL, result string) {
	if s.metrics != nil {
		s.metrics.trackerScrapes.WithLabelValues(trackerURL, result).Inc()
	}
}
