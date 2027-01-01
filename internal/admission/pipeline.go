package admission

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/originpins"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/banning"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	v2 "github.com/spencernorton/DH-Waypoint/processorapi/v2"
	"go.uber.org/zap"
)

// ErrReleaseAudioRejected indicates PostgreSQL's fail-closed
// publication_release_audio_v1() function rejected a candidate's release-level
// English audio proof during Stage 3 commit, causing rollback without DB writes.
var ErrReleaseAudioRejected = errors.New("admission: release_audio_v1 rejected")

// ErrReleaseTextLangRejected indicates PostgreSQL's fail-closed
// publication_text_lang_for_review_v1() function rejected a book candidate
// when RequireBookEnglishText is enabled, rolling back without DB writes.
var ErrReleaseTextLangRejected = errors.New("admission: release_text_lang_v1 rejected")

// IngestItem is a BEP-9 fetched torrent submitted by the crawler or offline replay.
type IngestItem struct {
	ReceivedAt       time.Time
	Validated        metainfo.ValidatedInfo
	Source           string // default "dht"
	Seeders          *uint
	Leechers         *uint
	OnAdmit          func(protocol.InfoHash) // optional callback (e.g. trigger scrape)
	retries          int
	unmatchedRetries int
	nextTryAt        time.Time
}

// ProcessorTarget describes the active pinned external processor step.
type ProcessorTarget struct {
	ID                  string
	Endpoint            string
	AuthEnv             string
	Contract            string
	Identity            v1.Identity
	Capabilities        []v1.Stage
	Features            []string
	Configuration       json.RawMessage
	ExecutionGeneration int64
	SafetyGeneration    int64
	PolicyGeneration    int64
	CoreGeneration      int64
	MMGLGeneration      int64
}

func (t ProcessorTarget) HasFeature(feature string) bool {
	return slices.Contains(t.Features, feature)
}

// ProcessorCaller abstracts external processor lookup and batched HTTP dispatch.
type ProcessorCaller interface {
	ActiveProcessor(ctx context.Context) (ProcessorTarget, error)
	ProcessBatch(ctx context.Context, target ProcessorTarget, jobs []v1.Job) ([]processors.BatchOutcome, error)
}

// OriginPinVerifier verifies game_pc candidates against signed origin_pins
// snapshots and canonical poll runs before admission.
type OriginPinVerifier interface {
	Verify(ctx context.Context, validated metainfo.ValidatedInfo, torrentName string, seenAt time.Time) (originpins.VerifyResult, error)
}

// AdmittedRelease carries all verified metadata required for Stage 3 atomic PG commit.
type AdmittedRelease struct {
	ReceivedAt       time.Time
	Identity         protocol.InfoHash
	Validated        metainfo.ValidatedInfo
	Torrent          model.Torrent
	Mapped           MappedResult
	Target           ProcessorTarget
	ProcessorResult  v1.Result
	Source           string
	Seeders          *uint
	Leechers         *uint
	EnglishDub       bool
	ApprovedFamily   string
	Audience         serving.Audience
	OriginPinID      *int64
	MatchDigest      string
	OriginID         string
	OriginCheckedAt  time.Time
	OriginProvenance string
	FullFileSummary  v1.FullFileSummary
}

// AdmitCommitter persists a single verified mapped release in one PG transaction.
type AdmitCommitter interface {
	CommitMapped(ctx context.Context, rel AdmittedRelease) error
}

// StageOutcome summarizes the final fate of an IngestItem.
type StageOutcome struct {
	Identity protocol.InfoHash
	Admitted bool
	Deferred bool // transient failure -> queued for retry, NOT negatively cached
	Stage    string
	Reason   negcache.Reason
	Detail   string
	Strategy string
	Content  *model.Content
}

// ImmediateSeedQueuer schedules newly committed public v1 info-hashes for
// fast-lane tracker scraping so authoritative seeder/leecher counts land
// before RSS consumers poll the release.
type ImmediateSeedQueuer interface {
	EnqueueImmediate(hash []byte)
}

// Pipeline executes Stage 0 -> Stage 1 -> Stage 2 -> Stage 3 in memory before PG.
type Pipeline struct {
	cfg                 Config
	requireEnglishAudio bool
	// admitEnglishTrackLikely lets a model-foreign or unknown candidate through
	// stage 1 so the catalogue can say whether the work is English-original.
	admitEnglishTrackLikely bool
	csam                    csamblocklist.Manager
	banning                 banning.Checker
	namePolicy              *namepolicy.Policy
	curation                *curation.Store
	negCache                *negcache.Store
	processor               ProcessorCaller
	originPins              OriginPinVerifier
	mapper                  CatalogMapper
	committer               AdmitCommitter
	seedQueuer              ImmediateSeedQueuer
	tap                     *TelemetryTap
	refusals                *refusalSampler
	metrics                 *Metrics
	logger                  *zap.SugaredLogger
	savePieces              bool
	saveFilesThreshold      uint

	inCh                chan IngestItem
	readyCh             chan IngestItem
	retryMu             sync.Mutex
	retries             []IngestItem
	unmatchedRetryDelay time.Duration // optional override for tests; default 15m -> 2h
	stopCh              chan struct{}
	wg                  sync.WaitGroup
	started             bool
	mu                  sync.Mutex
}

type PipelineParams struct {
	Config                  Config
	RequireEnglishAudio     bool
	AdmitEnglishTrackLikely bool
	CsamBlocklist           csamblocklist.Manager
	BanningChecker          banning.Checker
	NamePolicy              *namepolicy.Policy
	Curation                *curation.Store
	NegCache                *negcache.Store
	Processor               ProcessorCaller
	OriginPinVerifier       OriginPinVerifier
	Mapper                  CatalogMapper
	Committer               AdmitCommitter
	SeedQueuer              ImmediateSeedQueuer
	Metrics                 *Metrics
	Logger                  *zap.SugaredLogger
	SavePieces              bool
	SaveFilesThreshold      uint
}

func NewPipeline(p PipelineParams) *Pipeline {
	qCap := p.Config.QueueCapacity
	if qCap <= 0 {
		qCap = 1024
	}
	log := p.Logger
	if log == nil {
		log = zap.NewNop().Sugar()
	} else {
		log = log.Named("admission")
	}
	saveFilesThreshold := p.SaveFilesThreshold
	if saveFilesThreshold == 0 {
		saveFilesThreshold = 256
	}
	// Refusal sampling replaces the ordinary tap, so accepted torrents never
	// reach the sink in that mode.
	var (
		tap      *TelemetryTap
		refusals *refusalSampler
	)
	if p.Config.TelemetrySampleRefusals {
		refusals = newRefusalSampler(p.Config.TelemetrySinkDir, p.Config.TelemetryMaxBytes, p.Metrics, log)
	} else {
		tap = NewTelemetryTap(p.Config.TelemetrySinkDir, p.Config.TelemetryMaxBytes, p.Metrics)
	}
	return &Pipeline{
		cfg:                     p.Config,
		requireEnglishAudio:     p.RequireEnglishAudio,
		admitEnglishTrackLikely: p.AdmitEnglishTrackLikely,
		csam:                    p.CsamBlocklist,
		banning:                 p.BanningChecker,
		namePolicy:              p.NamePolicy,
		curation:                p.Curation,
		negCache:                p.NegCache,
		processor:               p.Processor,
		originPins:              p.OriginPinVerifier,
		mapper:                  p.Mapper,
		committer:               p.Committer,
		seedQueuer:              p.SeedQueuer,
		tap:                     tap,
		refusals:                refusals,
		metrics:                 p.Metrics,
		logger:                  log,
		savePieces:              p.SavePieces,
		saveFilesThreshold:      saveFilesThreshold,
		inCh:                    make(chan IngestItem, qCap),
		readyCh:                 make(chan IngestItem, min(qCap, p.Config.EffectiveBatchSize())),
		stopCh:                  make(chan struct{}),
	}
}

func (p *Pipeline) Enabled() bool {
	return p != nil && p.cfg.IsMappedOnly()
}

func (p *Pipeline) Start(ctx context.Context) {
	if !p.Enabled() {
		return
	}
	p.mu.Lock()
	if p.started {
		p.mu.Unlock()
		return
	}
	p.started = true
	p.mu.Unlock()

	workers := p.cfg.EffectiveWorkers()
	for i := 0; i < workers; i++ {
		p.wg.Add(1)
		go p.runWorker(ctx)
	}
	p.wg.Add(1)
	go p.runRetryPump(ctx)
}

func (p *Pipeline) Stop() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.started {
		p.mu.Unlock()
		p.tap.Close()
		p.refusals.Close()
		return
	}
	p.started = false
	close(p.stopCh)
	p.mu.Unlock()
	p.wg.Wait()
	p.tap.Close()
	p.refusals.Close()
}

// emitRefusal reports one final refusal to whichever telemetry sink is active.
func (p *Pipeline) emitRefusal(v metainfo.ValidatedInfo, decision *v1.Result, rec TelemetryRecord) {
	p.tap.Emit(rec)
	p.sampleRefusal(v, decision, rec)
}

// sampleRefusal offers one final refusal to the opt-in refusal sampler only.
func (p *Pipeline) sampleRefusal(v metainfo.ValidatedInfo, decision *v1.Result, rec TelemetryRecord) {
	p.refusals.Offer(v, rec, func() bool {
		if rec.Stage != "stage0" && !refusalInspectionComplete(decision) {
			return false
		}
		return p.mayRetainRefusal(v, rec.Stage)
	})
}

// mayRetainRefusal repeats the privacy checks right before a refusal is kept
// with its file list. The local blocklists may have changed while the torrent
// waited for the processor, and a stage 0 name refusal can stand for a hash
// the operator excluded.
func (p *Pipeline) mayRetainRefusal(v metainfo.ValidatedInfo, stage string) bool {
	// Stage 0 offers the record synchronously just after the identical
	// privacy gate. Only later stages have waited on external work.
	if stage != "stage0" && EvaluateStage0(v, p.csam, p.banning, nil, p.cfg.AllowedMediaFamilies).PrivacyExcluded {
		return false
	}
	return !slices.ContainsFunc(csamblocklist.ExpandIdentities(v.Identities, v.Identities.Canonical()), p.namePolicy.ExcludesHash)
}

// Recheck policy at dispatch, including retries and directly submitted batches.
// Private metadata must stay out of the telemetry stream at both entry points.
func (p *Pipeline) stage0(item *IngestItem) (protocol.InfoHash, Stage0Result) {
	v := item.Validated
	if v.Identities.V1 == nil && v.Identities.V2 == nil {
		return protocol.InfoHash{}, Stage0Result{Reason: negcache.ReasonUnsafePayload, Detail: "missing_identity"}
	}
	id := v.Identities.Canonical()
	s := EvaluateStage0WithCuration(v, p.csam, p.banning, p.namePolicy, p.cfg.AllowedMediaFamilies, p.activeCuration())
	if !s.Allowed {
		p.metrics.ObserveStage("stage0", "drop", s.Detail)
		if s.Reason == negcache.ReasonCSAM {
			if p.csam != nil && s.Detail == "banned_keyword" {
				p.csam.Observe(context.Background(), "admission_stage0", csamblocklist.ExpandIdentities(v.Identities, id)...)
			}
		} else {
			p.negCache.Put(id, s.Reason, p.negCacheTTL(s.Reason), time.Now())
		}
		if !s.PrivacyExcluded {
			p.emitRefusal(v, nil, TelemetryRecord{
				Stage: "stage0", Outcome: "drop", Reason: s.Detail, InfoHash: id.String(),
				Name: v.Info.BestName(), Size: s.TotalSize, FilesCount: s.FilesCount, PrimaryExt: s.PrimaryExt,
			})
		}
	}
	return id, s
}

// Submit checks local policy and queues eligible metadata for processing.
func (p *Pipeline) Submit(ctx context.Context, item IngestItem) bool {
	if !p.Enabled() {
		return false
	}
	t0 := time.Now()
	if item.ReceivedAt.IsZero() {
		item.ReceivedAt = t0
	}
	_, s0 := p.stage0(&item)
	p.metrics.ObserveLatency("stage0", time.Since(t0))
	if !s0.Allowed {
		return false
	}
	p.metrics.ObserveStage("stage0", "pass", "allowed")

	select {
	case p.inCh <- item:
		p.observeInputDepth()
		return true
	case <-ctx.Done():
		return false
	case <-p.stopCh:
		return false
	}
}

func (p *Pipeline) observeInputDepth() {
	if p.metrics != nil {
		p.metrics.inputDepth.Set(float64(len(p.inCh) + len(p.readyCh)))
	}
}

func (p *Pipeline) runWorker(ctx context.Context) {
	defer p.wg.Done()
	maxBatch := p.cfg.EffectiveBatchSize()
	linger := p.cfg.EffectiveBatchLinger()
	batch := make([]IngestItem, 0, maxBatch)
	timer := time.NewTimer(linger)
	timer.Stop()
	defer timer.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		p.processWorkerBatch(ctx, batch)
		clear(batch)
		batch = batch[:0]
	}
	defer flush()
	add := func(item IngestItem) {
		p.observeInputDepth()
		batch = append(batch, item)
		if len(batch) == maxBatch {
			timer.Stop()
			flush()
		} else if len(batch) == 1 {
			// Bound the wait from the first item, even under a steady trickle.
			timer.Reset(linger)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-p.stopCh:
			return
		case item := <-p.inCh:
			add(item)
		case item := <-p.readyCh:
			add(item)
		case <-timer.C:
			flush()
		}
	}
}

// A round covers either the original batch or at most two independent
// sub-batches. A ready status endpoint alone does not prove inference works.
type workerRound struct {
	held             []IngestItem
	transportFailure bool
	pause            bool
	answered         bool
}

// Keep unanswered work in memory. Start with a full batch, then try at
// most two smaller requests per round. Shrinking after a pause lets slow
// batches make progress without fanning out during an outage. Rotate
// untested items to the front when a crash takes the status endpoint down.
func (p *Pipeline) processWorkerBatch(ctx context.Context, batch []IngestItem) {
	size := len(batch)
	delay := time.Second
	first := true
	for len(batch) > 0 {
		var r workerRound
		for request := 0; request < 2 && len(batch) > 0; request++ {
			if !first || request != 0 {
				select {
				case <-ctx.Done():
					return
				case <-p.stopCh:
					return
				default:
				}
			}
			n := min(size, len(batch))
			p.processBatch(ctx, batch[:n], &r)
			batch = batch[n:]
			if r.pause {
				break
			}
		}
		if ctx.Err() != nil {
			return
		}
		if r.answered {
			delay = time.Second
			if len(r.held) == 1 && r.transportFailure {
				// Spend a retry only for a single failure alongside a
				// successful inference. Other untested items stay in batch.
				p.enqueueRetry(r.held[0], 0)
				r.held = nil
			}
		}
		startedFull := first
		first = false
		if len(r.held) == 0 {
			continue
		}
		batch = append(batch, r.held...)
		if r.transportFailure && size > 1 {
			size = (size + 1) / 2
			p.metrics.ObserveStage("stage1", "split", "transport_error")
			if !r.pause && (startedFull || r.answered) && len(batch) > 1 {
				continue
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-p.stopCh:
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(30*time.Second, delay*2)
		if r.transportFailure && size == 1 && !r.answered && len(batch) <= v1.MaxBatchJobs {
			// Even two individually failing inputs need a fresh comparison.
			// Take at most one per backoff interval, up to one protocol batch
			// plus one comparison per worker. Never combine these requests.
			select {
			case other := <-p.inCh:
				batch = append([]IngestItem{other}, batch...)
			case other := <-p.readyCh:
				batch = append([]IngestItem{other}, batch...)
			default:
			}
			p.observeInputDepth()
		}
	}
}

const (
	maxUnmatchedRetries      = 2
	defaultUnmatchedDelay1   = 15 * time.Minute
	defaultUnmatchedDelay2   = 2 * time.Hour
	promisingExhaustedNegTTL = 24 * time.Hour
)

func (p *Pipeline) unmatchedBackoff(attempt int) time.Duration {
	if p.unmatchedRetryDelay > 0 {
		return p.unmatchedRetryDelay * time.Duration(max(1, attempt))
	}
	if attempt <= 1 {
		return defaultUnmatchedDelay1
	}
	return defaultUnmatchedDelay2
}

// isPromisingUnmatched identifies well-formed movie/TV candidates that failed
// mapping (e.g. brand-new releases or freshly aired episodes not yet synced to
// local/TMDB catalogs) so they receive bounded retries instead of a 14-day
// negative-cache lockout.
func isPromisingUnmatched(tor model.Torrent, ct model.ContentType, res v1.Result) bool {
	if ct != model.ContentTypeMovie && ct != model.ContentTypeTvShow {
		return false
	}
	lowerName := strings.ToLower(tor.Name)
	for _, nonCatalog := range []string{"ufc.", "ufc ", "wwe.", "wwe ", "formula.1", "formula 1", "f1.20", "nba.", "nfl.", "nhl.", "mlb."} {
		if strings.Contains(lowerName, nonCatalog) {
			return false
		}
	}
	if len(ExtractExternalIDs(tor, ct)) > 0 {
		return true
	}
	if res.Proposal != nil && res.Proposal.Extraction != nil {
		if clean, y := CleanProcessorExtractedTitle(res.Proposal.Extraction.Title); len(clean) >= 3 && (res.Proposal.Extraction.Year >= 1920 || !y.IsNil() || res.Proposal.Extraction.Season != nil) {
			return true
		}
	}
	seed := classification.Result{
		ContentAttributes: classification.ContentAttributes{
			ContentType: model.NewNullContentType(ct),
		},
	}
	attrs, _ := parsers.ParseVideoContentWithOptions(tor, seed, parsers.ParseOptions{NoiseV2: true})
	if attrs.BaseTitle.Valid {
		clean, _ := CleanProcessorExtractedTitle(attrs.BaseTitle.String)
		if len(clean) >= 3 && (!attrs.Date.Year.IsNil() || len(attrs.Episodes) > 0) {
			return true
		}
	}
	return false
}

// enqueueUnmatchedRetry schedules a promising unmatched candidate for delayed
// re-evaluation while keeping at least half of the retry buffer reserved for
// transient processor errors. Returns true if queued.
func (p *Pipeline) enqueueUnmatchedRetry(item IngestItem, delay time.Duration) bool {
	if item.unmatchedRetries >= maxUnmatchedRetries {
		return false
	}
	item.unmatchedRetries++
	item.nextTryAt = time.Now().Add(delay)

	p.retryMu.Lock()
	capLimit := max(2, p.cfg.EffectiveRetryCapacity())
	unmatchedCap := max(1, capLimit/2)
	queued := false
	if len(p.retries) < unmatchedCap {
		p.retries = append(p.retries, item)
		queued = true
	}
	p.metrics.SetRetryDepth(len(p.retries))
	p.retryMu.Unlock()
	return queued
}

func (p *Pipeline) enqueueRetry(item IngestItem, retryAfter time.Duration) bool {
	if item.retries >= p.cfg.EffectiveMaxRetries() {
		p.metrics.ObserveStage("stage1", "drop_retry_exhausted", "transient_error")
		return false
	}
	item.retries++
	backoff := min(time.Hour, 5*time.Second<<min(item.retries-1, 10))
	item.nextTryAt = time.Now().Add(max(backoff, retryAfter))

	p.retryMu.Lock()
	capLimit := p.cfg.EffectiveRetryCapacity()
	queued := len(p.retries) < capLimit
	if queued {
		p.retries = append(p.retries, item)
	} else {
		p.metrics.ObserveStage("stage1", "drop_retry_full", "transient_error")
	}
	p.metrics.SetRetryDepth(len(p.retries))
	p.retryMu.Unlock()
	return queued
}

func (p *Pipeline) runRetryPump(ctx context.Context) {
	defer p.wg.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-p.stopCh:
			return
		case now := <-ticker.C:
			p.dispatchDueRetries(now)
		}
	}
}

func (p *Pipeline) dispatchDueRetries(now time.Time) {
	p.retryMu.Lock()
	defer p.retryMu.Unlock()
	if len(p.retries) == 0 {
		return
	}
	// Reuse the bounded queue. A busy input channel is not a
	// processor attempt and must not spend the retry budget.
	pending := p.retries[:0]
	for _, it := range p.retries {
		if !now.Before(it.nextTryAt) {
			select {
			case p.inCh <- it:
				continue
			default:
			}
			select {
			case p.readyCh <- it:
				// Reserve a route to the workers even when fresh arrivals
				// are already waiting to fill every slot in inCh.
				continue
			default:
			}
		}
		pending = append(pending, it)
	}
	clear(p.retries[len(pending):])
	p.retries = pending
	p.observeInputDepth()
	p.metrics.SetRetryDepth(len(pending))
}

// ProcessBatchImmediate runs all four admission stages synchronously.
func (p *Pipeline) ProcessBatchImmediate(ctx context.Context, items []IngestItem) []StageOutcome {
	return p.processBatch(ctx, items, nil)
}

func (p *Pipeline) processBatch(ctx context.Context, items []IngestItem, round *workerRound) []StageOutcome {
	outcomes := make([]StageOutcome, len(items))
	if len(items) == 0 {
		return outcomes
	}

	type stage1Candidate struct {
		idx      int
		item     IngestItem
		identity protocol.InfoHash
		torrent  model.Torrent
		s0       Stage0Result
	}

	survivors := make([]stage1Candidate, 0, len(items))
	for i, it := range items {
		identity, s0 := p.stage0(&it)
		if !s0.Allowed {
			outcomes[i] = StageOutcome{Identity: identity, Stage: "stage0", Reason: s0.Reason, Detail: s0.Detail}
			continue
		}
		if it.Source == "" {
			it.Source = "dht"
		}
		tor := model.TorrentFromMetadata(it.Validated, it.Source, p.savePieces, p.saveFilesThreshold)
		survivors = append(survivors, stage1Candidate{
			idx:      i,
			item:     it,
			identity: identity,
			torrent:  tor,
			s0:       s0,
		})
	}
	if len(survivors) == 0 {
		return outcomes
	}

	if p.processor == nil {
		for _, c := range survivors {
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage1", Detail: "processor_unconfigured"}
		}
		return outcomes
	}

	retryProcessor := func(item IngestItem, unavailable bool) bool {
		if round == nil || !unavailable {
			return p.enqueueRetry(item, 0)
		}
		p.metrics.ObserveStage("stage1", "hold", "processor_unavailable")
		round.held = append(round.held, item)
		return true
	}
	target, err := p.processor.ActiveProcessor(ctx)
	if err != nil {
		if round != nil {
			round.pause = true
		}
		p.logger.Debugw("active processor unavailable; deferring batch for retry", "count", len(survivors), "err", err)
		for _, c := range survivors {
			p.metrics.ObserveStage("stage1", "defer", "processor_unavailable")
			queued := retryProcessor(c.item, true)
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: queued, Stage: "stage1", Detail: "processor_unavailable"}
		}
		return outcomes
	}

	// Enforce explicit full_file_summary_v1 processor capability handshake:
	// fail closed for game families or torrents exceeding saveFilesThreshold
	// when the active processor does not advertise full_file_summary_v1.
	supportsFullSummary := target.HasFeature(v1.FeatureFullFileSummaryV1)
	eligible := make([]stage1Candidate, 0, len(survivors))
	for _, c := range survivors {
		// A torrent with only a v2 hash needs a processor that registered with the v2 contract.
		// Asking again soon would not change that; a later crawl finds the torrent again.
		if c.identity.IsV2() && target.Contract != v2.Contract {
			p.metrics.ObserveStage("stage1", "defer", "processor_missing_v2_identity")
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage1", Detail: "processor_missing_v2_identity"}
			continue
		}
		if p.requiresFullFileSummary(c.s0) && !supportsFullSummary {
			p.metrics.ObserveStage("stage1", "defer", "processor_missing_full_file_summary_v1")
			queued := p.enqueueRetry(c.item, 30*time.Second)
			outcomes[c.idx] = StageOutcome{
				Identity: c.identity,
				Deferred: queued,
				Stage:    "stage1",
				Detail:   "processor_missing_full_file_summary_v1",
			}
			continue
		}
		eligible = append(eligible, c)
	}
	if len(eligible) == 0 {
		return outcomes
	}
	survivors = eligible

	// Build v1.Jobs for batched /v1/process_batch inference.
	jobs := make([]v1.Job, len(survivors))
	deadline := time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339)
	for i := range survivors {
		jobs[i] = buildStage1JobWithSummary(survivors[i].identity, survivors[i].torrent, target, deadline, survivors[i].s0.FullFileSummary, supportsFullSummary)
	}

	t1 := time.Now()
	batchOut, err := p.processor.ProcessBatch(ctx, target, jobs)
	p.metrics.ObserveLatency("stage1", time.Since(t1))
	// Probe once for all failed items of the same request. In particular,
	// a rate limit is a signal to slow down, never to multiply requests.
	offline := sync.OnceValue(func() bool {
		checker, ok := p.processor.(interface {
			processorOffline(context.Context, ProcessorTarget) bool
		})
		return ok && checker.processorOffline(ctx, target)
	})
	transportFailed := func(err error) bool {
		if round == nil || !processors.IsTransportUnavailable(err) {
			return false
		}
		if processors.IsRateLimited(err) {
			round.pause = true
		} else {
			round.transportFailure = true
			round.pause = round.pause || offline()
		}
		return true
	}
	if err != nil || len(batchOut) != len(survivors) {
		unavailable := transportFailed(err)
		p.logger.Debugw("stage1 batch call failed; deferring for retry", "count", len(survivors), "err", err)
		for _, c := range survivors {
			p.metrics.ObserveStage("stage1", "defer", "transport_error")
			queued := retryProcessor(c.item, unavailable)
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: queued, Stage: "stage1", Detail: "transport_error"}
		}
		return outcomes
	}

	// Evaluate Stage 1 -> Stage 2 -> Stage 3 per candidate.
	for i, c := range survivors {
		bo := batchOut[i]
		if bo.Err != nil {
			p.metrics.ObserveStage("stage1", "defer", "item_error")
			queued := retryProcessor(c.item, transportFailed(bo.Err))
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: queued, Stage: "stage1", Detail: bo.Err.Error()}
			continue
		}

		res := bo.Result
		// A summary can support admission, but cannot authorize retaining paths
		// the processor never inspected. Match the evidence to this exact job.
		var inspected *v1.Result
		if p.refusals != nil && jobs[i].Input.FilesComplete && jobs[i].Binding == res.Binding {
			inspected = &res
		}
		// A valid batch can still contain transient item decisions. Never
		// turn those into long-lived scope exclusions for the next crawl.
		if res.Outcome == v1.Deferred || res.Outcome == v1.Failed {
			detail := "processor_" + string(res.Outcome)
			p.metrics.ObserveStage("stage1", "defer", detail)
			queued := p.enqueueRetry(c.item, time.Duration(res.RetryAfterSeconds)*time.Second)
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: queued, Stage: "stage1", Detail: detail}
			continue
		}
		if round != nil {
			round.answered = true
		}
		ct, approvedFamily, engConfirmed, rejReason, rejDetail := evaluateStage1DecisionForPolicy(
			res,
			p.cfg.EffectiveAllowedContentTypes(),
			c.s0.MatchedFamilies,
			p.requireEnglishAudio,
			p.admitEnglishTrackLikely,
		)
		// Passed stage 1 without a confirmed English main track: only the track-likely path does that
		// for video while English audio is required. The catalogue must now show an English-original work.
		trackLikely := isTrackLikelyPass(p.requireEnglishAudio, approvedFamily, engConfirmed, rejReason)
		adultP := curation.ParseAdultPFromTrace(res.Trace)
		curPolicy := p.activeCuration()
		if rejReason == negcache.ReasonNone && curPolicy != nil {
			if dec := curPolicy.EvaluateStage1Adult(adultP); !dec.Allowed {
				rejReason = dec.NegCache
				rejDetail = "curation_" + dec.Reason
			}
		}
		var (
			pinID            *int64
			matchDigest      string
			originID         string
			originCheckedAt  time.Time
			originProvenance string
			overrideNegTTL   time.Duration
		)
		if rejReason == negcache.ReasonNone && approvedFamily == processors.FamilyGamePC {
			if !p.cfg.OriginPinningEnabled || p.originPins == nil {
				// Origin-pinned PC games require an active verifier before
				// admission; fail closed cleanly at Stage 1 when disabled or unwired.
				rejReason = negcache.ReasonScopeExcluded
				rejDetail = "missing_origin_pin_verifier"
			} else {
				verRes, verr := p.originPins.Verify(ctx, c.item.Validated, c.torrent.Name, time.Now().UTC())
				if verr != nil {
					p.metrics.ObserveStage("stage1", "defer", "origin_pin_verify_error")
					queued := p.enqueueRetry(c.item, 0)
					outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: queued, Stage: "stage1", Detail: verr.Error()}
					continue
				}
				switch verRes.Disposition {
				case originpins.DispositionMatched:
					if verRes.Pin == nil || verRes.Pin.ID <= 0 {
						rejReason = negcache.ReasonScopeExcluded
						rejDetail = "origin_pin_missing_id"
					} else {
						idCopy := verRes.Pin.ID
						pinID = &idCopy
						matchDigest = verRes.MatchDigest
						originID = verRes.OriginID
						originCheckedAt = verRes.CheckedAt
						originProvenance = verRes.ProvenanceLabel
					}
				case originpins.DispositionShortHold:
					rejReason = negcache.ReasonScopeExcluded
					rejDetail = "origin_pin_short_hold"
					overrideNegTTL = verRes.HoldTTL
					if overrideNegTTL < originpins.MinShortHoldTTL || overrideNegTTL > originpins.MaxShortHoldTTL {
						overrideNegTTL = originpins.DefaultShortHoldTTL
					}
				case originpins.DispositionImpersonated:
					rejReason = negcache.ReasonJunkMalware
					rejDetail = "impersonated_origin"
				case originpins.DispositionHybridMismatch:
					rejReason = negcache.ReasonUnsafePayload
					rejDetail = "origin_pin_hybrid_mismatch"
				case originpins.DispositionQuarantinedOrRevoked:
					rejReason = negcache.ReasonScopeExcluded
					rejDetail = "origin_pin_revoked_or_quarantined"
				default:
					rejReason = negcache.ReasonScopeExcluded
					rejDetail = "unverified_pc_game_origin"
				}
			}
		}
		if rejReason != negcache.ReasonNone {
			p.metrics.ObserveStage("stage1", "drop", rejDetail)
			ttl := p.negCacheTTL(rejReason)
			if overrideNegTTL > 0 {
				ttl = overrideNegTTL
			}
			now := time.Now()
			suppressTap := rejReason == negcache.ReasonCSAM ||
				(res.Proposal != nil && res.Proposal.Exclusion != nil && isCSAMTelemetrySensitive(res.Proposal.Exclusion.Reason))
			if rejReason == negcache.ReasonCSAM {
				ids := csamblocklist.ExpandIdentities(c.item.Validated.Identities, c.identity)
				// Never persist ReasonCSAM in negcache.bin (avoids storing any
				// distinguishable CSAM entries alongside double-hashes); local
				// csamblocklist observation blocks every identity and wire ID.
				if p.csam != nil {
					p.csam.Observe(ctx, "admission_processor", ids...)
				}
			} else {
				p.negCache.Put(c.identity, rejReason, ttl, now)
			}
			if !suppressTap {
				p.emitRefusal(c.item.Validated, inspected, TelemetryRecord{
					Stage:       "stage1",
					Outcome:     "drop",
					Reason:      rejDetail,
					InfoHash:    c.identity.String(),
					Name:        c.torrent.Name,
					Size:        c.s0.TotalSize,
					FilesCount:  c.s0.FilesCount,
					PrimaryExt:  c.s0.PrimaryExt,
					ContentType: string(ct),
				})
			}
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage1", Reason: rejReason, Detail: rejDetail}
			continue
		}
		if trackLikely {
			p.metrics.ObserveStage("stage1", "pass", "track_likely_"+string(ct))
		} else {
			p.metrics.ObserveStage("stage1", "pass", string(ct))
		}

		// Admitted game releases persist full compressed file bundles up to
		// GameSaveFilesThreshold so later re-reviews never suffer truncation.
		commitTorrent := c.torrent
		if (approvedFamily == processors.FamilyGameROM || approvedFamily == processors.FamilyGamePC) &&
			p.cfg.EffectiveGameSaveFilesThreshold() > p.saveFilesThreshold &&
			c.s0.FilesCount > int(p.saveFilesThreshold) {
			commitTorrent = model.TorrentFromMetadata(c.item.Validated, c.item.Source, p.savePieces, p.cfg.EffectiveGameSaveFilesThreshold())
		}

		// Stage 2: Dual-Extraction Catalog Mapping (content_id IS NOT NULL invariant).
		t2 := time.Now()
		if p.mapper == nil {
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage2", Detail: "mapper_unconfigured"}
			continue
		}
		mapCtx := ctx
		if curPolicy != nil {
			mapCtx = classifier.WithSearchIncludeAdult(ctx, !curPolicy.Policy.TMDBExcludeAdultSearch)
		}
		mapped, merr := p.mapper.Map(mapCtx, MapCandidate{
			Torrent:          commitTorrent,
			ContentType:      ct,
			ProcessorResult:  res,
			EnglishConfirmed: engConfirmed,
		})
		p.metrics.ObserveLatency("stage2", time.Since(t2))
		if merr != nil {
			if errors.Is(merr, classification.ErrUnmatched) {
				promising := isPromisingUnmatched(commitTorrent, ct, res)
				negTTL := time.Duration(0)
				detail := "unmapped"
				if promising {
					negTTL = promisingExhaustedNegTTL
					if c.item.unmatchedRetries < maxUnmatchedRetries {
						delay := p.unmatchedBackoff(c.item.unmatchedRetries + 1)
						if p.enqueueUnmatchedRetry(c.item, delay) {
							negTTL = delay
							detail = "unmapped_retry_queued"
							p.metrics.ObserveStage("stage2", "retry_unmapped", "promising_unmapped")
						}
					}
				}
				p.metrics.ObserveStage("stage2", "drop", detail)
				p.negCache.Put(c.identity, negcache.ReasonUnmapped, negTTL, time.Now())
				rec := TelemetryRecord{
					Stage:       "stage2",
					Outcome:     "drop",
					Reason:      detail,
					InfoHash:    c.identity.String(),
					Name:        commitTorrent.Name,
					Size:        c.s0.TotalSize,
					FilesCount:  c.s0.FilesCount,
					PrimaryExt:  c.s0.PrimaryExt,
					ContentType: string(ct),
				}
				p.tap.Emit(rec)
				if detail != "unmapped_retry_queued" { // not final: the catalogue is asked again
					p.sampleRefusal(c.item.Validated, inspected, rec)
				}
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage2", Reason: negcache.ReasonUnmapped, Detail: detail}
			} else {
				p.metrics.ObserveStage("stage2", "defer", "mapper_error")
				queued := p.enqueueRetry(c.item, 0)
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: queued, Stage: "stage2", Detail: merr.Error()}
			}
			continue
		}
		mappedRefusal := func(stage, reason string) TelemetryRecord {
			return TelemetryRecord{
				Stage:        stage,
				Outcome:      "drop",
				Reason:       reason,
				InfoHash:     c.identity.String(),
				Name:         commitTorrent.Name,
				Size:         c.s0.TotalSize,
				FilesCount:   c.s0.FilesCount,
				PrimaryExt:   c.s0.PrimaryExt,
				ContentType:  string(mapped.Content.Type),
				MappedSource: mapped.Content.Source,
				MappedID:     mapped.Content.ID,
			}
		}
		if mapped.Content.ID == "" || mapped.Content.Source == "" {
			p.metrics.ObserveStage("stage2", "drop", "empty_content_id")
			p.negCache.Put(c.identity, negcache.ReasonUnmapped, 0, time.Now())
			p.sampleRefusal(c.item.Validated, inspected, mappedRefusal("stage2", "empty_content_id"))
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage2", Reason: negcache.ReasonUnmapped, Detail: "empty_content_id"}
			continue
		}

		// Stage 2b: a candidate that skipped the English-main check must map to an
		// English-original work. The commit's SQL rule makes the final call; this
		// drops the rest before they are written and rolled back.
		// A match to the other content type (the weak-evidence fallback) is not enough here either:
		// the model's own category and the catalogue disagree, and the release is already model-foreign.
		if trackLikely && (mapped.Content.Type != ct || !mappedOriginalIsEnglish(mapped)) {
			detail := "track_likely_original_language"
			if mapped.Content.Type != ct {
				detail = "track_likely_cross_type"
			}
			p.metrics.ObserveStage("stage2", "drop", detail)
			p.negCache.Put(c.identity, negcache.ReasonNonEnglish, p.negCacheTTL(negcache.ReasonNonEnglish), time.Now())
			rec := mappedRefusal("stage2", detail)
			rec.Name = c.torrent.Name
			p.emitRefusal(c.item.Validated, inspected, rec)
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage2", Reason: negcache.ReasonNonEnglish, Detail: detail}
			continue
		}

		// Stage 2b: Post-map curation policy (original language / English dub /
		// TMDB adult / softcore / per-title overrides for video; explicit adult
		// checks for non-video families).
		englishDub := false
		if curPolicy != nil && approvedFamily == processors.FamilyVideo {
			dec := curPolicy.EvaluatePostMap(buildPostMapInput(commitTorrent, mapped, adultP))
			if !dec.Allowed {
				detail := "curation_" + dec.Reason
				p.metrics.ObserveStage("stage2", "drop", detail)
				p.negCache.Put(c.identity, dec.NegCache, p.negCacheTTL(dec.NegCache), time.Now())
				rec := mappedRefusal("stage2", detail)
				p.tap.Emit(rec)
				if dec.Reason != "blocked_tmdb_id" { // the operator blocked this title
					p.sampleRefusal(c.item.Validated, inspected, rec)
				}
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage2", Reason: dec.NegCache, Detail: detail}
				continue
			}
			englishDub = dec.EnglishDub
		} else if curPolicy != nil && curPolicy.Policy.Enabled {
			adultBlocked := mapped.Content.Adult.Valid && mapped.Content.Adult.Bool
			adultDetail := "curation_content_adult"
			if !adultBlocked {
				if dec := curPolicy.EvaluatePreMapAdultOnly(mapped.Content.Title, nil); !dec.Allowed {
					adultBlocked = true
					adultDetail = "curation_" + dec.Reason
				}
			}
			if adultBlocked {
				p.metrics.ObserveStage("stage2", "drop", adultDetail)
				p.negCache.Put(c.identity, negcache.ReasonAdult, p.negCacheTTL(negcache.ReasonAdult), time.Now())
				p.sampleRefusal(c.item.Validated, inspected, mappedRefusal("stage2", adultDetail))
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage2", Reason: negcache.ReasonAdult, Detail: adultDetail}
				continue
			}
		}
		p.metrics.ObserveStage("stage2", "pass", mapped.Strategy)

		// Stage 3: Single-transaction PG commit + immediate DH-TMS wake.
		t3 := time.Now()
		if p.committer == nil {
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage3", Detail: "committer_unconfigured"}
			continue
		}
		audience := serving.AudiencePublic
		if approvedFamily == processors.FamilyGameROM || approvedFamily == processors.FamilyGamePC {
			audience = serving.AudienceMemberOnly
		}
		err := p.committer.CommitMapped(ctx, AdmittedRelease{
			ReceivedAt:       c.item.ReceivedAt,
			Identity:         c.identity,
			Validated:        c.item.Validated,
			Torrent:          commitTorrent,
			Mapped:           mapped,
			Target:           target,
			ProcessorResult:  res,
			Source:           c.item.Source,
			Seeders:          c.item.Seeders,
			Leechers:         c.item.Leechers,
			EnglishDub:       englishDub,
			ApprovedFamily:   approvedFamily,
			Audience:         audience,
			OriginPinID:      pinID,
			MatchDigest:      matchDigest,
			OriginID:         originID,
			OriginCheckedAt:  originCheckedAt,
			OriginProvenance: originProvenance,
			FullFileSummary:  c.s0.FullFileSummary,
		})
		p.metrics.ObserveLatency("stage3", time.Since(t3))
		if err != nil {
			if errors.Is(err, ErrReleaseAudioRejected) {
				p.metrics.ObserveStage("stage3", "drop", "release_audio_rejected")
				var raErr *ReleaseAudioRejectedError
				if errors.As(err, &raErr) {
					p.metrics.ObserveStage3AudioReject(classifyStage3AudioVerdict(raErr))
				} else {
					p.metrics.ObserveStage3AudioReject("unknown")
				}
				p.negCache.Put(c.identity, negcache.ReasonNonEnglish, 0, time.Now())
				p.sampleRefusal(c.item.Validated, inspected, mappedRefusal("stage3", "release_audio_rejected"))
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage3", Reason: negcache.ReasonNonEnglish, Detail: "release_audio_rejected"}
			} else if errors.Is(err, ErrFileEvidenceInconsistent) {
				// Only a new source revision or a reviewed correction can remove this conflict.
				// Leave other decisions and the negative cache alone.
				p.metrics.ObserveStage("stage3", "drop", "file_evidence_inconsistent")
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage3", Detail: "file_evidence_inconsistent"}
			} else if errors.Is(err, ErrReleaseTextLangRejected) {
				p.metrics.ObserveStage("stage3", "drop", "release_text_lang_rejected")
				p.negCache.Put(c.identity, negcache.ReasonNonEnglish, 0, time.Now())
				p.sampleRefusal(c.item.Validated, inspected, mappedRefusal("stage3", "release_text_lang_rejected"))
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage3", Reason: negcache.ReasonNonEnglish, Detail: "release_text_lang_rejected"}
			} else {
				p.metrics.ObserveStage("stage3", "defer", "commit_error")
				p.logger.Warnw("stage3 commit failed; deferring for retry", "hash", c.identity.String(), "err", err)
				queued := p.enqueueRetry(c.item, 0)
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: queued, Stage: "stage3", Detail: err.Error()}
			}
			continue
		}

		if trackLikely {
			p.metrics.ObserveStage("stage3", "admit_track_likely", mapped.Strategy)
		} else {
			p.metrics.ObserveStage("stage3", "admit", mapped.Strategy)
		}
		if p.seedQueuer != nil {
			if raw := c.identity.Bytes(); len(raw) == 20 {
				p.seedQueuer.EnqueueImmediate(raw)
			}
		}
		p.tap.Emit(TelemetryRecord{
			Stage:        "stage3",
			Outcome:      "admit",
			Reason:       mapped.Strategy,
			InfoHash:     c.identity.String(),
			Name:         c.torrent.Name,
			Size:         c.s0.TotalSize,
			FilesCount:   c.s0.FilesCount,
			PrimaryExt:   c.s0.PrimaryExt,
			ContentType:  string(mapped.Content.Type),
			MappedSource: mapped.Content.Source,
			MappedID:     mapped.Content.ID,
		})
		if c.item.OnAdmit != nil {
			c.item.OnAdmit(c.identity)
		}
		contentCopy := mapped.Content
		outcomes[c.idx] = StageOutcome{
			Identity: c.identity,
			Admitted: true,
			Stage:    "stage3",
			Detail:   "admitted",
			Strategy: mapped.Strategy,
			Content:  &contentCopy,
		}
	}

	return outcomes
}

func classifyStage3AudioVerdict(err *ReleaseAudioRejectedError) string {
	if err == nil {
		return "unknown"
	}
	if err.OverThreshold {
		return "over_threshold"
	}
	switch err.Verdict {
	case "conflict", "unknown", "unknown_dub", "unknown_pack_audio", "foreign", "missing_receipt", "unresolved_media_type", "english_track_likely":
		return err.Verdict
	default:
		return "other"
	}
}

func (p *Pipeline) requiresFullFileSummary(s0 Stage0Result) bool {
	if s0.FullFileSummary.TotalFiles > int64(p.saveFilesThreshold) {
		return true
	}
	return slices.Contains(s0.MatchedFamilies, processors.FamilyGameROM) ||
		slices.Contains(s0.MatchedFamilies, processors.FamilyGamePC)
}

// isTrackLikelyPass reports a video candidate that passed stage 1 without a confirmed English
// main track. Book and game families never carry an English-audio claim, so they never count.
func isTrackLikelyPass(requireEnglishAudio bool, family string, engConfirmed bool, reason negcache.Reason) bool {
	return requireEnglishAudio && family == processors.FamilyVideo && !engConfirmed && reason == negcache.ReasonNone
}

func evaluateStage1Decision(res v1.Result, requireEnglishAudio, admitEnglishTrackLikely bool) (model.ContentType, bool, negcache.Reason, string) {
	ct, _, eng, reason, detail := evaluateStage1DecisionForPolicy(
		res,
		[]string{string(model.ContentTypeMovie), string(model.ContentTypeTvShow)},
		[]string{processors.FamilyVideo},
		requireEnglishAudio,
		admitEnglishTrackLikely,
	)
	return ct, eng, reason, detail
}

func isCanonicalCSAMExclusionReason(reason string) bool {
	return csamblocklist.IsCanonicalExclusionReason(reason)
}

func isCSAMTelemetrySensitive(reason string) bool {
	return csamblocklist.IsTelemetrySensitiveExclusionReason(reason)
}

func evaluateStage1DecisionForPolicy(
	res v1.Result,
	allowedContentTypes []string,
	matchedFamilies []string,
	requireEnglishAudio bool,
	admitEnglishTrackLikely bool,
) (model.ContentType, string, bool, negcache.Reason, string) {
	if res.Outcome == v1.Excluded {
		reasonStr := ""
		if res.Proposal != nil && res.Proposal.Exclusion != nil {
			reasonStr = strings.ToLower(res.Proposal.Exclusion.Reason)
		}
		switch {
		case isCanonicalCSAMExclusionReason(reasonStr):
			return "", "", false, negcache.ReasonCSAM, "csam_content"
		case strings.Contains(reasonStr, "adult") || strings.Contains(reasonStr, "xxx"):
			return "", "", false, negcache.ReasonAdult, "adult_content"
		case strings.Contains(reasonStr, "junk") || strings.Contains(reasonStr, "malware") || strings.Contains(reasonStr, "trap"):
			return "", "", false, negcache.ReasonJunkMalware, "junk_or_malware"
		default:
			return "", "", false, negcache.ReasonScopeExcluded, "processor_excluded"
		}
	}
	if res.Outcome != v1.Completed || res.Proposal == nil {
		return "", "", false, negcache.ReasonScopeExcluded, "processor_not_completed"
	}
	if res.Proposal.Exclusion != nil {
		if isCanonicalCSAMExclusionReason(res.Proposal.Exclusion.Reason) {
			return "", "", false, negcache.ReasonCSAM, "csam_content"
		}
		return "", "", false, negcache.ReasonScopeExcluded, "proposal_exclusion"
	}

	rawCT := strings.ToLower(strings.TrimSpace(res.Proposal.ContentType))
	if rawCT == string(model.ContentTypeXxx) {
		return "", "", false, negcache.ReasonAdult, "content_type_xxx"
	}
	isAllowedCT := false
	for _, allowed := range allowedContentTypes {
		if strings.EqualFold(strings.TrimSpace(allowed), rawCT) {
			isAllowedCT = true
			break
		}
	}
	if !isAllowedCT {
		return "", "", false, negcache.ReasonScopeExcluded, "unsupported_content_type"
	}

	var (
		ct             model.ContentType
		approvedFamily string
	)
	switch rawCT {
	case string(model.ContentTypeMovie):
		ct = model.ContentTypeMovie
		if slices.Contains(matchedFamilies, processors.FamilyVideo) {
			approvedFamily = processors.FamilyVideo
		}
	case string(model.ContentTypeTvShow):
		ct = model.ContentTypeTvShow
		if slices.Contains(matchedFamilies, processors.FamilyVideo) {
			approvedFamily = processors.FamilyVideo
		}
	case string(model.ContentTypeEbook):
		ct = model.ContentTypeEbook
		if slices.Contains(matchedFamilies, processors.FamilyBook) {
			approvedFamily = processors.FamilyBook
		}
	case string(model.ContentTypeGame):
		ct = model.ContentTypeGame
		switch {
		case slices.Contains(matchedFamilies, processors.FamilyGameROM):
			approvedFamily = processors.FamilyGameROM
		case slices.Contains(matchedFamilies, processors.FamilyGamePC):
			approvedFamily = processors.FamilyGamePC
		}
	default:
		return "", "", false, negcache.ReasonScopeExcluded, "unsupported_content_type"
	}

	if approvedFamily == "" {
		return "", "", false, negcache.ReasonScopeExcluded, "family_mismatch"
	}

	if approvedFamily == processors.FamilyVideo {
		engConfirmed := isEnglishAudioConfirmed(res)
		if requireEnglishAudio && !engConfirmed {
			if admitEnglishTrackLikely && modelDeclinedEnglish(res, ct) {
				return ct, approvedFamily, false, negcache.ReasonNone, ""
			}
			return ct, approvedFamily, false, negcache.ReasonNonEnglish, "non_english_audio"
		}
		return ct, approvedFamily, engConfirmed, negcache.ReasonNone, ""
	}
	return ct, approvedFamily, false, negcache.ReasonNone, ""
}

// modelDeclinedEnglish mirrors the receipt conditions of the SQL rule
// publication_english_track_likely_v1: a completed movie or TV receipt that is not
// anime, where the model said foreign or unknown. Anything else (a missing field,
// "none", "english") is not a candidate. The SQL rule at commit decides.
func modelDeclinedEnglish(res v1.Result, ct model.ContentType) bool {
	// SQL requires proposal.language.audio to be a JSON array (a nil slice marshals to null).
	if res.Proposal == nil || res.Proposal.Language == nil || res.Proposal.Language.Audio == nil {
		return false
	}
	if len(res.Trace) == 0 || (ct != model.ContentTypeMovie && ct != model.ContentTypeTvShow) {
		return false
	}
	var tr struct {
		AudioLanguage string `json:"audio_language"`
		Anime         *bool  `json:"anime"`
		NeuralHeads   struct {
			Category string `json:"category"`
		} `json:"neural_heads"`
	}
	if json.Unmarshal(res.Trace, &tr) != nil || tr.Anime == nil || *tr.Anime {
		return false
	}
	if tr.NeuralHeads.Category != "movie" && tr.NeuralHeads.Category != "tv_show" {
		return false
	}
	return tr.AudioLanguage == "foreign" || tr.AudioLanguage == "unknown"
}

func mappedOriginalIsEnglish(mapped MappedResult) bool {
	return mapped.Content.OriginalLanguage.Valid && mapped.Content.OriginalLanguage.Language.ID() == "en"
}

func isEnglishAudioConfirmed(res v1.Result) bool {
	if res.Proposal == nil || res.Proposal.Language == nil {
		return false
	}
	lang := res.Proposal.Language
	if lang.Evidence != "metadata_claim" && lang.Evidence != "verified_reference" {
		return false
	}
	if lang.EnglishAudio == "sub" || lang.EnglishAudio == "none" {
		return false
	}
	hasEn := false
	for _, a := range lang.Audio {
		if strings.EqualFold(strings.TrimSpace(a), "en") {
			hasEn = true
			break
		}
	}
	if !hasEn {
		return false
	}
	// Check trace.audio_language if populated (matches SQL publication_release_audio_v1).
	if len(res.Trace) > 0 {
		var tr struct {
			AudioLanguage string `json:"audio_language"`
		}
		if json.Unmarshal(res.Trace, &tr) == nil && tr.AudioLanguage != "" && tr.AudioLanguage != "english" {
			return false
		}
	}
	return true
}

func buildStage1Job(identity protocol.InfoHash, tor model.Torrent, target ProcessorTarget, deadline string) v1.Job {
	return buildStage1JobWithSummary(identity, tor, target, deadline, v1.FullFileSummary{}, false)
}

func buildStage1JobWithSummary(
	identity protocol.InfoHash,
	tor model.Torrent,
	target ProcessorTarget,
	deadline string,
	summary v1.FullFileSummary,
	includeFullSummary bool,
) v1.Job {
	files := make([]v1.File, 0, len(tor.Files))
	if tor.FilesStatus == model.FilesStatusSingle || len(tor.Files) == 0 {
		files = append(files, v1.File{Path: tor.Name, Size: int64(tor.Size)})
	} else {
		for _, f := range tor.Files {
			files = append(files, v1.File{Path: f.Path, Size: int64(f.Size)})
		}
	}
	fc := int64(len(files))
	if tor.FilesCount.Valid {
		fc = int64(tor.FilesCount.Uint)
	}
	cfg := target.Configuration
	if len(cfg) == 0 {
		cfg = json.RawMessage(`{}`)
	}
	cfgDigest := sha256Hex(cfg)
	inputRev := sha256Hex([]byte(identity.String() + "|" + tor.Name))
	pipeRev := sha256Hex([]byte("admission-v1|" + target.ID + "|" + target.Identity.ArtifactDigest))
	jobID := sha256Hex([]byte("admit|" + identity.String() + "|" + pipeRev + "|" + inputRev))

	caps := target.Capabilities
	if len(caps) == 0 {
		caps = []v1.Stage{v1.Classify, v1.Extract, v1.Language, v1.Policy}
	}
	stage := v1.Classify
	if !slices.Contains(caps, stage) {
		stage = caps[0]
	}

	var summaryPtr *v1.FullFileSummary
	if includeFullSummary && summary.ScannerVersion != "" {
		sCopy := summary
		summaryPtr = &sCopy
	}

	contract := v1.Contract // the batch call exists only in v1
	if identity.IsV2() {
		contract = v2.Contract
	}

	return v1.Job{
		Binding: v1.Binding{
			Contract:            contract,
			JobID:               jobID,
			InputRevision:       inputRev,
			PipelineRevision:    pipeRev,
			ConfigurationDigest: cfgDigest,
			Processor:           target.Identity,
			Stage:               stage,
		},
		Capabilities:  caps,
		Configuration: cfg,
		Deadline:      deadline,
		Input: v1.Input{
			InfoHash:        identity.String(),
			Name:            tor.Name,
			Size:            int64(tor.Size),
			FilesComplete:   tor.FilesStatus != model.FilesStatusOverThreshold && fc == int64(len(files)),
			FileCount:       &fc,
			Files:           files,
			FullFileSummary: summaryPtr,
			Deterministic: v1.Deterministic{
				ProcessingOutcome: "not_attempted",
				MatchingOutcome:   "not_attempted",
			},
		},
	}
}

func (p *Pipeline) activeCuration() *curation.CompiledPolicy {
	if p == nil || p.curation == nil {
		return nil
	}
	return p.curation.Current()
}

func (p *Pipeline) negCacheTTL(reason negcache.Reason) time.Duration {
	if reason == negcache.ReasonNonEnglish {
		if cp := p.activeCuration(); cp != nil && cp.Policy.NonEnglishNegcacheTTLHours > 0 {
			return time.Duration(cp.Policy.NonEnglishNegcacheTTLHours) * time.Hour
		}
	}
	return 0
}

func buildPostMapInput(tor model.Torrent, mapped MappedResult, adultP *float64) curation.PostMapInput {
	filePaths := make([]string, 0, len(tor.Files))
	for _, f := range tor.Files {
		if f.Path != "" {
			filePaths = append(filePaths, f.Path)
		}
	}
	var spoken []string
	for _, a := range mapped.Content.Attributes {
		if strings.HasPrefix(a.Key, tmdb.AttrKeySpokenLanguagePrefix) && a.Value != "" {
			spoken = append(spoken, a.Value)
		}
	}
	origLang := ""
	if mapped.Content.OriginalLanguage.Valid {
		origLang = mapped.Content.OriginalLanguage.Language.ID()
	}
	return curation.PostMapInput{
		ReleaseName:      tor.Name,
		FilePaths:        filePaths,
		ParsedTitle:      mapped.Attributes.BaseTitle.String,
		ContentType:      mapped.Content.Type,
		ContentSource:    mapped.Content.Source,
		ContentID:        mapped.Content.ID,
		Title:            mapped.Content.Title,
		OriginalTitle:    mapped.Content.OriginalTitle.String,
		OriginalLanguage: origLang,
		Adult:            mapped.Content.Adult.Valid && mapped.Content.Adult.Bool,
		VoteCount:        int(mapped.Content.VoteCount.Uint),
		Overview:         mapped.Content.Overview.String,
		SpokenLanguages:  spoken,
		AdultP:           adultP,
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
