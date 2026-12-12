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
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/banning"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"go.uber.org/zap"
)

// ErrReleaseAudioRejected indicates PostgreSQL's fail-closed
// publication_release_audio_v1() function rejected a candidate's release-level
// English audio proof during Stage 3 commit, causing rollback without DB writes.
var ErrReleaseAudioRejected = errors.New("admission: release_audio_v1 rejected")

// IngestItem is a BEP-9 fetched torrent submitted by the crawler or offline replay.
type IngestItem struct {
	Validated metainfo.ValidatedInfo
	Source    string // default "dht"
	Seeders   *uint
	Leechers  *uint
	OnAdmit   func(protocol.InfoHash) // optional callback (e.g. trigger scrape)
	retries   int
	nextTryAt time.Time
}

// ProcessorTarget describes the active pinned external processor step.
type ProcessorTarget struct {
	ID                  string
	Endpoint            string
	AuthEnv             string
	Identity            v1.Identity
	Capabilities        []v1.Stage
	Configuration       json.RawMessage
	ExecutionGeneration int64
	SafetyGeneration    int64
	PolicyGeneration    int64
	CoreGeneration      int64
	MMGLGeneration      int64
}

// ProcessorCaller abstracts external processor lookup and batched HTTP dispatch.
type ProcessorCaller interface {
	ActiveProcessor(ctx context.Context) (ProcessorTarget, error)
	ProcessBatch(ctx context.Context, target ProcessorTarget, jobs []v1.Job) ([]processors.BatchOutcome, error)
}

// AdmittedRelease carries all verified metadata required for Stage 3 atomic PG commit.
type AdmittedRelease struct {
	Identity        protocol.InfoHash
	Validated       metainfo.ValidatedInfo
	Torrent         model.Torrent
	Mapped          MappedResult
	Target          ProcessorTarget
	ProcessorResult v1.Result
	Source          string
	Seeders         *uint
	Leechers        *uint
	EnglishDub      bool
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

// Pipeline executes Stage 0 -> Stage 1 -> Stage 2 -> Stage 3 in memory before PG.
type Pipeline struct {
	cfg                 Config
	requireEnglishAudio bool
	csam                csamblocklist.Manager
	banning             banning.Checker
	namePolicy          *namepolicy.Policy
	curation            *curation.Store
	negCache            *negcache.Store
	processor           ProcessorCaller
	mapper              CatalogMapper
	committer           AdmitCommitter
	tap                 *TelemetryTap
	metrics             *Metrics
	logger              *zap.SugaredLogger
	savePieces          bool
	saveFilesThreshold  uint

	inCh    chan IngestItem
	retryMu sync.Mutex
	retries []IngestItem
	stopCh  chan struct{}
	wg      sync.WaitGroup
	started bool
	mu      sync.Mutex
}

type PipelineParams struct {
	Config              Config
	RequireEnglishAudio bool
	CsamBlocklist       csamblocklist.Manager
	BanningChecker      banning.Checker
	NamePolicy          *namepolicy.Policy
	Curation            *curation.Store
	NegCache            *negcache.Store
	Processor           ProcessorCaller
	Mapper              CatalogMapper
	Committer           AdmitCommitter
	Metrics             *Metrics
	Logger              *zap.SugaredLogger
	SavePieces          bool
	SaveFilesThreshold  uint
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
	return &Pipeline{
		cfg:                 p.Config,
		requireEnglishAudio: p.RequireEnglishAudio,
		csam:                p.CsamBlocklist,
		banning:             p.BanningChecker,
		namePolicy:          p.NamePolicy,
		curation:            p.Curation,
		negCache:            p.NegCache,
		processor:           p.Processor,
		mapper:              p.Mapper,
		committer:           p.Committer,
		tap:                 NewTelemetryTap(p.Config.TelemetrySinkDir, p.Config.TelemetryMaxBytes, p.Metrics),
		metrics:             p.Metrics,
		logger:              log,
		savePieces:          p.SavePieces,
		saveFilesThreshold:  saveFilesThreshold,
		inCh:                make(chan IngestItem, qCap),
		stopCh:              make(chan struct{}),
	}
}

func (p *Pipeline) Enabled() bool {
	return p != nil && p.cfg.IsMappedOnly()
}

func (p *Pipeline) Start(ctx context.Context) {
	if p == nil || !p.cfg.IsMappedOnly() {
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
		if p.tap != nil {
			p.tap.Close()
		}
		return
	}
	p.started = false
	close(p.stopCh)
	p.mu.Unlock()
	p.wg.Wait()
	if p.tap != nil {
		p.tap.Close()
	}
}

// Submit runs Stage 0 synchronously (<10us) and enqueues survivors for Stage 1..3.
// Returns true if the item passed Stage 0 and was accepted into the pipeline queue.
func (p *Pipeline) Submit(ctx context.Context, item IngestItem) bool {
	if p == nil || !p.cfg.IsMappedOnly() {
		return false
	}
	if item.Validated.Identities.V1 == nil && item.Validated.Identities.V2 == nil {
		return false
	}
	identity := item.Validated.Identities.Canonical()
	t0 := time.Now()
	s0 := EvaluateStage0WithCuration(item.Validated, p.csam, p.banning, p.namePolicy, p.cfg.AllowedMediaFamilies, p.activeCuration())
	p.metrics.ObserveLatency("stage0", time.Since(t0))
	if !s0.Allowed {
		p.metrics.ObserveStage("stage0", "drop", s0.Detail)
		p.negCache.Put(identity, s0.Reason, p.negCacheTTL(s0.Reason), time.Now())
		if !s0.PrivacyExcluded {
			p.tap.Emit(TelemetryRecord{
				Stage:      "stage0",
				Outcome:    "drop",
				Reason:     s0.Detail,
				InfoHash:   identity.String(),
				Name:       item.Validated.Info.BestName(),
				Size:       s0.TotalSize,
				FilesCount: s0.FilesCount,
				PrimaryExt: s0.PrimaryExt,
			})
		}
		return false
	}
	p.metrics.ObserveStage("stage0", "pass", "allowed")

	select {
	case p.inCh <- item:
		return true
	case <-ctx.Done():
		return false
	case <-p.stopCh:
		return false
	}
}

func (p *Pipeline) runWorker(ctx context.Context) {
	defer p.wg.Done()
	maxBatch := p.cfg.EffectiveBatchSize()
	linger := p.cfg.EffectiveBatchLinger()
	batch := make([]IngestItem, 0, maxBatch)
	timer := time.NewTimer(linger)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		_ = p.ProcessBatchImmediate(ctx, batch)
		clear(batch) // release metadata and callbacks while the worker is idle
		batch = batch[:0]
	}

	for {
		if len(batch) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-p.stopCh:
				return
			case item := <-p.inCh:
				batch = append(batch, item)
				if len(batch) >= maxBatch {
					flush()
				} else {
					timer.Reset(linger)
				}
			}
			continue
		}

		select {
		case <-ctx.Done():
			flush()
			return
		case <-p.stopCh:
			flush()
			return
		case item := <-p.inCh:
			batch = append(batch, item)
			if len(batch) >= maxBatch {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				flush()
			}
		case <-timer.C:
			flush()
		}
	}
}

func (p *Pipeline) enqueueRetry(item IngestItem, retryAfter time.Duration) {
	if item.retries >= p.cfg.EffectiveMaxRetries() {
		p.metrics.ObserveStage("stage1", "drop_retry_exhausted", "transient_error")
		return
	}
	item.retries++
	backoff := min(time.Hour, 5*time.Second<<min(item.retries-1, 10))
	item.nextTryAt = time.Now().Add(max(backoff, retryAfter))

	p.retryMu.Lock()
	capLimit := p.cfg.EffectiveRetryCapacity()
	if len(p.retries) < capLimit {
		p.retries = append(p.retries, item)
	} else {
		p.metrics.ObserveStage("stage1", "drop_retry_full", "transient_error")
	}
	p.metrics.SetRetryDepth(len(p.retries))
	p.retryMu.Unlock()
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
		}
		pending = append(pending, it)
	}
	clear(p.retries[len(pending):])
	p.retries = pending
	p.metrics.SetRetryDepth(len(pending))
}

// ProcessBatchImmediate executes Stage 0 (if called directly), Stage 1, Stage 2,
// and Stage 3 synchronously on a slice of up to 32 IngestItems.
func (p *Pipeline) ProcessBatchImmediate(ctx context.Context, items []IngestItem) []StageOutcome {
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
	now := time.Now()
	for i, it := range items {
		if it.Validated.Identities.V1 == nil && it.Validated.Identities.V2 == nil {
			outcomes[i] = StageOutcome{Stage: "stage0", Reason: negcache.ReasonUnsafePayload, Detail: "missing_identity"}
			continue
		}
		identity := it.Validated.Identities.Canonical()
		s0 := EvaluateStage0WithCuration(it.Validated, p.csam, p.banning, p.namePolicy, p.cfg.AllowedMediaFamilies, p.activeCuration())
		if !s0.Allowed {
			p.metrics.ObserveStage("stage0", "drop", s0.Detail)
			p.negCache.Put(identity, s0.Reason, p.negCacheTTL(s0.Reason), now)
			if !s0.PrivacyExcluded {
				p.tap.Emit(TelemetryRecord{
					Stage:      "stage0",
					Outcome:    "drop",
					Reason:     s0.Detail,
					InfoHash:   identity.String(),
					Name:       it.Validated.Info.BestName(),
					Size:       s0.TotalSize,
					FilesCount: s0.FilesCount,
					PrimaryExt: s0.PrimaryExt,
				})
			}
			outcomes[i] = StageOutcome{Identity: identity, Stage: "stage0", Reason: s0.Reason, Detail: s0.Detail}
			continue
		}
		src := it.Source
		if src == "" {
			src = "dht"
		}
		tor := model.TorrentFromMetadata(it.Validated, src, p.savePieces, p.saveFilesThreshold)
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

	target, err := p.processor.ActiveProcessor(ctx)
	if err != nil {
		p.logger.Debugw("active processor unavailable; deferring batch for retry", "count", len(survivors), "err", err)
		for _, c := range survivors {
			p.metrics.ObserveStage("stage1", "defer", "processor_unavailable")
			p.enqueueRetry(c.item, 0)
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage1", Detail: "processor_unavailable"}
		}
		return outcomes
	}

	// Build v1.Jobs for batched /v1/process_batch inference.
	jobs := make([]v1.Job, len(survivors))
	deadline := time.Now().UTC().Add(30 * time.Second).Format(time.RFC3339)
	for i := range survivors {
		jobs[i] = buildStage1Job(survivors[i].identity, survivors[i].torrent, target, deadline)
	}

	t1 := time.Now()
	batchOut, err := p.processor.ProcessBatch(ctx, target, jobs)
	p.metrics.ObserveLatency("stage1", time.Since(t1))
	if err != nil || len(batchOut) != len(survivors) {
		p.logger.Debugw("stage1 batch call failed; deferring for retry", "count", len(survivors), "err", err)
		for _, c := range survivors {
			p.metrics.ObserveStage("stage1", "defer", "transport_error")
			p.enqueueRetry(c.item, 0)
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage1", Detail: "transport_error"}
		}
		return outcomes
	}

	// Evaluate Stage 1 -> Stage 2 -> Stage 3 per candidate.
	for i, c := range survivors {
		bo := batchOut[i]
		if bo.Err != nil {
			p.metrics.ObserveStage("stage1", "defer", "item_error")
			p.enqueueRetry(c.item, 0)
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage1", Detail: bo.Err.Error()}
			continue
		}

		res := bo.Result
		// A valid batch can still contain transient item decisions. Never
		// turn those into long-lived scope exclusions for the next crawl.
		if res.Outcome == v1.Deferred || res.Outcome == v1.Failed {
			detail := "processor_" + string(res.Outcome)
			p.metrics.ObserveStage("stage1", "defer", detail)
			p.enqueueRetry(c.item, time.Duration(res.RetryAfterSeconds)*time.Second)
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage1", Detail: detail}
			continue
		}
		ct, engConfirmed, rejReason, rejDetail := evaluateStage1Decision(res, p.requireEnglishAudio)
		adultP := curation.ParseAdultPFromTrace(res.Trace)
		curPolicy := p.activeCuration()
		if rejReason == negcache.ReasonNone && curPolicy != nil {
			if dec := curPolicy.EvaluateStage1Adult(adultP); !dec.Allowed {
				rejReason = dec.NegCache
				rejDetail = "curation_" + dec.Reason
			}
		}
		if rejReason != negcache.ReasonNone {
			p.metrics.ObserveStage("stage1", "drop", rejDetail)
			p.negCache.Put(c.identity, rejReason, p.negCacheTTL(rejReason), time.Now())
			p.tap.Emit(TelemetryRecord{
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
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage1", Reason: rejReason, Detail: rejDetail}
			continue
		}
		p.metrics.ObserveStage("stage1", "pass", string(ct))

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
			Torrent:          c.torrent,
			ContentType:      ct,
			ProcessorResult:  res,
			EnglishConfirmed: engConfirmed,
		})
		p.metrics.ObserveLatency("stage2", time.Since(t2))
		if merr != nil {
			if errors.Is(merr, classification.ErrUnmatched) {
				p.metrics.ObserveStage("stage2", "drop", "unmapped")
				p.negCache.Put(c.identity, negcache.ReasonUnmapped, 0, time.Now())
				p.tap.Emit(TelemetryRecord{
					Stage:       "stage2",
					Outcome:     "drop",
					Reason:      "unmapped",
					InfoHash:    c.identity.String(),
					Name:        c.torrent.Name,
					Size:        c.s0.TotalSize,
					FilesCount:  c.s0.FilesCount,
					PrimaryExt:  c.s0.PrimaryExt,
					ContentType: string(ct),
				})
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage2", Reason: negcache.ReasonUnmapped, Detail: "unmapped"}
			} else {
				p.metrics.ObserveStage("stage2", "defer", "mapper_error")
				p.enqueueRetry(c.item, 0)
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage2", Detail: merr.Error()}
			}
			continue
		}
		if mapped.Content.ID == "" || mapped.Content.Source == "" {
			p.metrics.ObserveStage("stage2", "drop", "empty_content_id")
			p.negCache.Put(c.identity, negcache.ReasonUnmapped, 0, time.Now())
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage2", Reason: negcache.ReasonUnmapped, Detail: "empty_content_id"}
			continue
		}

		// Stage 2b: Post-map curation policy (original language / English dub /
		// TMDB adult / softcore / per-title overrides).
		englishDub := false
		if curPolicy != nil {
			dec := curPolicy.EvaluatePostMap(buildPostMapInput(c.torrent, mapped, adultP))
			if !dec.Allowed {
				detail := "curation_" + dec.Reason
				p.metrics.ObserveStage("stage2", "drop", detail)
				p.negCache.Put(c.identity, dec.NegCache, p.negCacheTTL(dec.NegCache), time.Now())
				p.tap.Emit(TelemetryRecord{
					Stage:        "stage2",
					Outcome:      "drop",
					Reason:       detail,
					InfoHash:     c.identity.String(),
					Name:         c.torrent.Name,
					Size:         c.s0.TotalSize,
					FilesCount:   c.s0.FilesCount,
					PrimaryExt:   c.s0.PrimaryExt,
					ContentType:  string(mapped.Content.Type),
					MappedSource: mapped.Content.Source,
					MappedID:     mapped.Content.ID,
				})
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage2", Reason: dec.NegCache, Detail: detail}
				continue
			}
			englishDub = dec.EnglishDub
		}
		p.metrics.ObserveStage("stage2", "pass", mapped.Strategy)

		// Stage 3: Single-transaction PG commit + immediate DH-TMS wake.
		t3 := time.Now()
		if p.committer == nil {
			outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage3", Detail: "committer_unconfigured"}
			continue
		}
		src := c.item.Source
		if src == "" {
			src = "dht"
		}
		err := p.committer.CommitMapped(ctx, AdmittedRelease{
			Identity:        c.identity,
			Validated:       c.item.Validated,
			Torrent:         c.torrent,
			Mapped:          mapped,
			Target:          target,
			ProcessorResult: res,
			Source:          src,
			Seeders:         c.item.Seeders,
			Leechers:        c.item.Leechers,
			EnglishDub:      englishDub,
		})
		p.metrics.ObserveLatency("stage3", time.Since(t3))
		if err != nil {
			if errors.Is(err, ErrReleaseAudioRejected) {
				p.metrics.ObserveStage("stage3", "drop", "release_audio_rejected")
				p.negCache.Put(c.identity, negcache.ReasonNonEnglish, 0, time.Now())
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Stage: "stage3", Reason: negcache.ReasonNonEnglish, Detail: "release_audio_rejected"}
			} else {
				p.metrics.ObserveStage("stage3", "defer", "commit_error")
				p.logger.Warnw("stage3 commit failed; deferring for retry", "hash", c.identity.String(), "err", err)
				p.enqueueRetry(c.item, 0)
				outcomes[c.idx] = StageOutcome{Identity: c.identity, Deferred: true, Stage: "stage3", Detail: err.Error()}
			}
			continue
		}

		p.metrics.ObserveStage("stage3", "admit", mapped.Strategy)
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

func evaluateStage1Decision(res v1.Result, requireEnglishAudio bool) (model.ContentType, bool, negcache.Reason, string) {
	if res.Outcome == v1.Excluded {
		reasonStr := ""
		if res.Proposal != nil && res.Proposal.Exclusion != nil {
			reasonStr = strings.ToLower(res.Proposal.Exclusion.Reason)
		}
		switch {
		case strings.Contains(reasonStr, "adult") || strings.Contains(reasonStr, "xxx"):
			return "", false, negcache.ReasonAdult, "adult_content"
		case strings.Contains(reasonStr, "junk") || strings.Contains(reasonStr, "malware") || strings.Contains(reasonStr, "trap"):
			return "", false, negcache.ReasonJunkMalware, "junk_or_malware"
		default:
			return "", false, negcache.ReasonScopeExcluded, "processor_excluded"
		}
	}
	if res.Outcome != v1.Completed || res.Proposal == nil {
		return "", false, negcache.ReasonScopeExcluded, "processor_not_completed"
	}
	if res.Proposal.Exclusion != nil {
		return "", false, negcache.ReasonScopeExcluded, "proposal_exclusion"
	}

	var ct model.ContentType
	switch strings.ToLower(strings.TrimSpace(res.Proposal.ContentType)) {
	case string(model.ContentTypeMovie):
		ct = model.ContentTypeMovie
	case string(model.ContentTypeTvShow):
		ct = model.ContentTypeTvShow
	case string(model.ContentTypeXxx):
		return "", false, negcache.ReasonAdult, "content_type_xxx"
	default:
		return "", false, negcache.ReasonScopeExcluded, "unsupported_content_type"
	}

	engConfirmed := isEnglishAudioConfirmed(res)
	if requireEnglishAudio && !engConfirmed {
		return ct, false, negcache.ReasonNonEnglish, "non_english_audio"
	}
	return ct, engConfirmed, negcache.ReasonNone, ""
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

	return v1.Job{
		Binding: v1.Binding{
			Contract:            v1.Contract,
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
			InfoHash:      identity.String(),
			Name:          tor.Name,
			Size:          int64(tor.Size),
			FilesComplete: tor.FilesStatus != model.FilesStatusOverThreshold && fc == int64(len(files)),
			FileCount:     &fc,
			Files:         files,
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
