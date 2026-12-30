package admission

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mi "github.com/anacrolix/torrent/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	v2 "github.com/spencernorton/DH-Waypoint/processorapi/v2"
	"github.com/stretchr/testify/require"
)

type stubCSAM struct {
	csamblocklist.Manager
	blocked  map[protocol.InfoHash]bool
	mu       sync.Mutex
	observed []observedCSAMCall
}

type observedCSAMCall struct {
	source string
	hashes []protocol.InfoHash
}

func (s *stubCSAM) IsBlocked(h protocol.InfoHash) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blocked[h]
}

func (s *stubCSAM) Observe(_ context.Context, source string, hashes ...protocol.InfoHash) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blocked == nil {
		s.blocked = map[protocol.InfoHash]bool{}
	}
	for _, h := range hashes {
		s.blocked[h] = true
	}
	s.observed = append(s.observed, observedCSAMCall{
		source: source,
		hashes: append([]protocol.InfoHash(nil), hashes...),
	})
}

type stubLocalSearch struct {
	byTitle map[string]model.Content
}

func (s stubLocalSearch) ContentByID(context.Context, model.ContentRef) (model.Content, error) {
	return model.Content{}, classification.ErrUnmatched
}
func (s stubLocalSearch) ContentBySearch(_ context.Context, ct model.ContentType, title string, year model.Year) (model.Content, error) {
	k := strings.ToLower(strings.TrimSpace(title))
	if c, ok := s.byTitle[k]; ok && c.Type == ct {
		if !year.IsNil() && !c.ReleaseYear.IsNil() && c.ReleaseYear != year {
			return model.Content{}, classification.ErrUnmatched
		}
		return c, nil
	}
	return model.Content{}, classification.ErrUnmatched
}
func (s stubLocalSearch) ContentCandidatesBySearch(context.Context, model.ContentType, string, model.Year, int) ([]model.Content, error) {
	return nil, nil
}

var _ classifier.LocalSearch = stubLocalSearch{}

type stubProcessor struct {
	target    ProcessorTarget
	failBatch error
	calls     atomic.Int32
	fn        func(v1.Job) (v1.Result, error)
}

func (s *stubProcessor) ActiveProcessor(context.Context) (ProcessorTarget, error) {
	return s.target, nil
}
func (s *stubProcessor) ProcessBatch(_ context.Context, _ ProcessorTarget, jobs []v1.Job) ([]processors.BatchOutcome, error) {
	s.calls.Add(1)
	if s.failBatch != nil {
		return nil, s.failBatch
	}
	out := make([]processors.BatchOutcome, len(jobs))
	for i, j := range jobs {
		r, err := s.fn(j)
		out[i] = processors.BatchOutcome{Result: r, Err: err}
	}
	return out, nil
}

type stubSeedQueuer struct {
	mu     sync.Mutex
	queued [][]byte
}

func (q *stubSeedQueuer) EnqueueImmediate(hash []byte) {
	q.mu.Lock()
	q.queued = append(q.queued, append([]byte(nil), hash...))
	q.mu.Unlock()
}

type stubCommitter struct {
	mu        sync.Mutex
	committed []AdmittedRelease
	failErr   error
}

func (c *stubCommitter) CommitMapped(_ context.Context, rel AdmittedRelease) error {
	if c.failErr != nil {
		return c.failErr
	}
	c.mu.Lock()
	c.committed = append(c.committed, rel)
	c.mu.Unlock()
	return nil
}

func makeValidatedTorrent(seed uint64, name string, private bool, files []mi.FileInfo, singleLen int64) metainfo.ValidatedInfo {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], seed)
	sum := sha1.Sum(b[:])
	h := protocol.InfoHashV1(protocol.ID(sum))
	var privPtr *bool
	if private {
		p := true
		privPtr = &p
	}
	info := metainfo.Info{
		Name:    name,
		Private: privPtr,
		Length:  singleLen,
		Files:   files,
	}
	valFiles := files
	if len(valFiles) == 0 && singleLen > 0 {
		valFiles = []mi.FileInfo{{Path: []string{name}, Length: singleLen}}
	}
	return metainfo.ValidatedInfo{
		Info:       info,
		Files:      valFiles,
		Identities: protocol.TorrentIdentities{V1: &h},
	}
}

func TestAdmissionPipelineEndToEndMappedOnlyInvariants(t *testing.T) {
	tapDir := t.TempDir()
	nc, err := negcache.Open(negcache.Config{Enabled: true, MaxEntries: 16_384}, negcache.NewMetrics())
	require.NoError(t, err)
	defer func() { require.NoError(t, nc.Close()) }()

	np, err := namepolicy.New(namepolicy.Config{Enabled: true})
	require.NoError(t, err)

	csamItem := makeValidatedTorrent(1, "Synthetic.CSAM.Test.2025.mkv", false, nil, 1_000_000_000)
	privItem := makeValidatedTorrent(2, "Synthetic.Private.2025.mkv", true, nil, 1_000_000_000)
	hanItem := makeValidatedTorrent(3, "Synthetic.电影.2025.mkv", false, nil, 1_000_000_000)
	exeItem := makeValidatedTorrent(4, "Synthetic.Movie.2025", false, []mi.FileInfo{
		{Path: []string{"Movie.mkv"}, Length: 900_000_000},
		{Path: []string{"CodecInstaller.exe"}, Length: 1_000_000},
	}, 0)
	pdfItem := makeValidatedTorrent(5, "Synthetic.Ebook.2025.pdf", false, nil, 5_000_000)
	foreignItem := makeValidatedTorrent(6, "French.Film.2025.1080p.mkv", false, nil, 1_500_000_000)
	unmappedItem := makeValidatedTorrent(7, "UFC.312.Main.Card.2025.1080p.mkv", false, nil, 3_000_000_000)
	goodGoItem := makeValidatedTorrent(8, "From [ExampleSite] - The.Matrix.1999.1080p.BluRay.mkv", false, nil, 2_000_000_000)
	goodProcFallback := makeValidatedTorrent(9, "WeirdReleaseHeader_xyz_1080p.mkv", false, nil, 2_000_000_000)

	target := ProcessorTarget{
		ID: "synthetic-proc",
		Identity: v1.Identity{
			ID:             "synthetic-proc",
			Version:        "4.1.0",
			ModelVersion:   "v4",
			PolicyVersion:  "p4",
			ArtifactDigest: strings.Repeat("a", 64),
		},
		ExecutionGeneration: 29,
		SafetyGeneration:    29,
		PolicyGeneration:    29,
		CoreGeneration:      29,
		MMGLGeneration:      29,
	}

	proc := &stubProcessor{
		target: target,
		fn: func(j v1.Job) (v1.Result, error) {
			switch {
			case strings.Contains(j.Input.Name, "French.Film"):
				return v1.Result{
					Binding: j.Binding,
					Outcome: v1.Completed,
					Proposal: &v1.Proposal{
						ContentType: "movie",
						Language:    &v1.LanguageClaim{Audio: []string{"fr"}, Evidence: "metadata_claim"},
					},
					Trace: json.RawMessage(`{"audio_language":"foreign","anime":false}`),
				}, nil
			case strings.Contains(j.Input.Name, "WeirdReleaseHeader"):
				return v1.Result{
					Binding: j.Binding,
					Outcome: v1.Completed,
					Proposal: &v1.Proposal{
						ContentType: "movie",
						Extraction:  &v1.Extraction{Title: "Arrival 2016 1080p WEB-DL", Year: 2016},
						Language:    &v1.LanguageClaim{Audio: []string{"en"}, Evidence: "metadata_claim"},
					},
					Trace: json.RawMessage(`{"audio_language":"english","anime":false}`),
				}, nil
			default:
				return v1.Result{
					Binding: j.Binding,
					Outcome: v1.Completed,
					Proposal: &v1.Proposal{
						ContentType: "movie",
						Language:    &v1.LanguageClaim{Audio: []string{"en"}, Evidence: "metadata_claim"},
					},
					Trace: json.RawMessage(`{"audio_language":"english","anime":false}`),
				}, nil
			}
		},
	}

	mapper := &VideoCatalogMapper{
		Local: stubLocalSearch{
			byTitle: map[string]model.Content{
				"the matrix": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "603", Title: "The Matrix", ReleaseYear: 1999},
				"arrival":    {Type: model.ContentTypeMovie, Source: "tmdb", ID: "329865", Title: "Arrival", ReleaseYear: 2016},
			},
		},
	}
	committer := &stubCommitter{}
	seedQ := &stubSeedQueuer{}

	pipe := NewPipeline(PipelineParams{
		Config: Config{
			Mode:                 ModeMappedOnly,
			AllowedMediaFamilies: []string{"video"},
			BatchSize:            32,
			TelemetrySinkDir:     tapDir,
			TelemetryMaxBytes:    10 * 1024 * 1024,
		},
		RequireEnglishAudio: true,
		CsamBlocklist:       &stubCSAM{blocked: map[protocol.InfoHash]bool{csamItem.Identities.Canonical(): true}},
		NamePolicy:          np,
		NegCache:            nc,
		Processor:           proc,
		Mapper:              mapper,
		Committer:           committer,
		SeedQueuer:          seedQ,
		Metrics:             NewMetrics(),
	})

	batch := []IngestItem{
		{Validated: csamItem},
		{Validated: privItem},
		{Validated: hanItem},
		{Validated: exeItem},
		{Validated: pdfItem},
		{Validated: foreignItem},
		{Validated: unmappedItem},
		{Validated: goodGoItem},
		{Validated: goodProcFallback},
	}
	outs := pipe.ProcessBatchImmediate(context.Background(), batch)
	require.Len(t, outs, 9)

	// Stage 0 drops never reached Stage 1 processor!
	require.Equal(t, 1, int(proc.calls.Load()), "Stage 1 must batch all 4 Stage-0 survivors into ONE single /v1/process_batch call")
	require.Equal(t, negcache.ReasonCSAM, outs[0].Reason)
	require.Equal(t, negcache.ReasonPrivate, outs[1].Reason)
	require.Equal(t, negcache.ReasonNamePolicy, outs[2].Reason)
	require.Equal(t, negcache.ReasonUnsafePayload, outs[3].Reason)
	require.Equal(t, negcache.ReasonNoAllowedMedia, outs[4].Reason)

	// Stage 1 drops non-English before Stage 2 mapper
	require.Equal(t, negcache.ReasonNonEnglish, outs[5].Reason)

	// Stage 2 drops unmapped (ZERO PG writes!)
	require.Equal(t, negcache.ReasonUnmapped, outs[6].Reason)

	// Stage 3 admits ONLY the 2 mapped English movies (Pass 1 Go NoiseV2 + Pass 2 Processor span_bio fallback!)
	require.True(t, outs[7].Admitted)
	require.Equal(t, "go_local", outs[7].Strategy)
	require.Equal(t, "603", outs[7].Content.ID)

	require.True(t, outs[8].Admitted)
	require.Equal(t, "proc_local", outs[8].Strategy)
	require.Equal(t, "329865", outs[8].Content.ID)

	require.Len(t, committer.committed, 2)
	require.Len(t, seedQ.queued, 2, "fast-lane seed scraper must receive only the 2 admitted v1 hashes")

	// Negative cache holds dropped non-CSAM items (1..6) and NONE of the CSAM (0) or admitted (7..8) hashes.
	now := time.Now().Add(time.Minute)
	_, csamNegHit := nc.Contains(batch[0].Validated.Identities.Canonical(), now)
	require.False(t, csamNegHit, "CSAM item 0 must NOT be persisted in negcache")
	for idx := 1; idx <= 6; idx++ {
		_, hit := nc.Contains(batch[idx].Validated.Identities.Canonical(), now)
		require.True(t, hit, "dropped item %d must be in negcache", idx)
	}
	for idx := 7; idx <= 8; idx++ {
		_, hit := nc.Contains(batch[idx].Validated.Identities.Canonical(), now)
		require.False(t, hit, "admitted item %d must NOT be in negcache", idx)
	}

	// Telemetry tap must NEVER contain CSAM or private torrent hashes/names!
	pipe.Stop()
	files, err := os.ReadDir(tapDir)
	require.NoError(t, err)
	require.NotEmpty(t, files)
	rawTap, err := os.ReadFile(filepath.Join(tapDir, files[0].Name()))
	require.NoError(t, err)
	tapText := string(rawTap)
	require.NotContains(t, tapText, "Synthetic.CSAM.Test")
	require.NotContains(t, tapText, csamItem.Identities.Canonical().String())
	require.NotContains(t, tapText, "Synthetic.Private")
	require.NotContains(t, tapText, privItem.Identities.Canonical().String())
	require.Contains(t, tapText, "The.Matrix.1999")
	require.Contains(t, tapText, "UFC.312")
}

func TestAdmissionTransientProcessorFailureNeverNegCaches(t *testing.T) {
	nc, err := negcache.Open(negcache.Config{Enabled: true, MaxEntries: 16_384}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, nc.Close()) }()

	item := makeValidatedTorrent(42, "Inception.2010.1080p.BluRay.mkv", false, nil, 2_000_000_000)
	proc := &stubProcessor{failBatch: errors.New("service_unavailable")}

	pipe := NewPipeline(PipelineParams{
		Config: Config{
			Mode:                 ModeMappedOnly,
			AllowedMediaFamilies: []string{"video"},
			RetryQueueCapacity:   16,
		},
		NegCache:  nc,
		Processor: proc,
		Metrics:   NewMetrics(),
	})

	outs := pipe.ProcessBatchImmediate(context.Background(), []IngestItem{{Validated: item}})
	require.Len(t, outs, 1)
	require.True(t, outs[0].Deferred)
	require.False(t, outs[0].Admitted)

	// Crucial invariant: transient outage MUST NOT poison negcache!
	_, hit := nc.Contains(item.Identities.Canonical(), time.Now().Add(time.Second))
	require.False(t, hit, "transient processor failure must never write to negcache")
}

func TestProcessorTransientOutcomesRetryWithoutRejection(t *testing.T) {
	for _, o := range []v1.Outcome{v1.Deferred, v1.Failed} {
		t.Run(string(o), func(t *testing.T) {
			nc, err := negcache.Open(negcache.Config{Enabled: true, MaxEntries: 16384}, nil)
			require.NoError(t, err)
			defer nc.Close()
			v := makeValidatedTorrent(111, "Synthetic.Orbit.2025.1080p.mkv", false, nil, 900000000)
			r := v1.Result{Outcome: o}
			if o == v1.Deferred {
				r.RetryAfterSeconds = 90
			}
			p := NewPipeline(PipelineParams{Config: Config{Mode: ModeMappedOnly, AllowedMediaFamilies: []string{"video"}, MaxRetries: 1}, NegCache: nc, Processor: curationStubProcCaller{res: r}, Metrics: NewMetrics()})
			start := time.Now()
			got := p.ProcessBatchImmediate(t.Context(), []IngestItem{{Validated: v}})
			require.True(t, got[0].Deferred)
			require.Len(t, p.retries, 1)
			require.False(t, p.retries[0].nextTryAt.Before(start.Add(time.Duration(max(5, r.RetryAfterSeconds))*time.Second)))
			retry := p.retries
			p.retries = nil
			got = p.ProcessBatchImmediate(t.Context(), retry)
			require.False(t, got[0].Deferred, "an exhausted item has no scheduled retry")
			require.Empty(t, p.retries)
			_, hit := nc.Contains(v.Identities.Canonical(), time.Now())
			require.False(t, hit)
		})
	}
}

func TestStage1ReportsTruncatedPacks(t *testing.T) {
	v := makeValidatedTorrent(44, "Synthetic.Orbit.S01", false, []mi.FileInfo{
		{Path: []string{"S01E01.mkv"}, Length: 800000000},
		{Path: []string{"S01E02.mkv"}, Length: 800000000},
	}, 0)
	for _, limit := range []uint{1, 2} {
		tor := model.TorrentFromMetadata(v, "dht", false, limit)
		j := buildStage1Job(tor.InfoHash, tor, ProcessorTarget{}, "")
		require.Equal(t, int64(2), *j.Input.FileCount)
		require.Len(t, j.Input.Files, int(limit))
		require.Equal(t, limit == 2, j.Input.FilesComplete)
	}
}

func TestRetryBackpressureDoesNotExhaustAttempts(t *testing.T) {
	p := NewPipeline(PipelineParams{Config: Config{QueueCapacity: 1, MaxRetries: 1}, Metrics: NewMetrics()})
	p.inCh <- IngestItem{}
	p.readyCh <- IngestItem{}
	start := time.Now()
	p.enqueueRetry(IngestItem{Source: "ready"}, 0)
	p.enqueueRetry(IngestItem{Source: "later"}, time.Minute)
	for range 3 {
		p.dispatchDueRetries(start.Add(10 * time.Second))
		require.Len(t, p.retries, 2)
		require.Equal(t, 1, p.retries[0].retries)
	}
	<-p.readyCh
	p.dispatchDueRetries(start.Add(10 * time.Second))
	require.Len(t, p.inCh, 1)
	require.Equal(t, "ready", (<-p.readyCh).Source)
	require.Len(t, p.retries, 1)
	require.Equal(t, "later", p.retries[0].Source)
}

type offlineProcessor struct {
	*stubProcessor
	online atomic.Bool
	probes atomic.Int32
}

func (s *offlineProcessor) ActiveProcessor(context.Context) (ProcessorTarget, error) {
	s.probes.Add(1)
	if !s.online.Load() {
		return ProcessorTarget{}, errors.New("no active processor")
	}
	return s.target, nil
}

func TestWorkerBackpressuresAcrossProcessorOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var recovered atomic.Int32
		proc := &offlineProcessor{stubProcessor: &stubProcessor{fn: func(j v1.Job) (v1.Result, error) {
			recovered.Add(1)
			return v1.Result{Binding: j.Binding, Outcome: v1.Completed, Proposal: &v1.Proposal{}}, nil
		}}}
		cfg := NewDefaultConfig()
		cfg.Mode, cfg.Workers, cfg.BatchSize, cfg.QueueCapacity = ModeMappedOnly, 1, 2, 2
		p := NewPipeline(PipelineParams{Config: cfg, Processor: proc, Metrics: NewMetrics()})
		p.Start(t.Context())
		defer p.Stop()
		var submitted atomic.Int32
		go func() {
			for i := range 12 {
				v := makeValidatedTorrent(uint64(i+1), "Synthetic.Orbit.2025.1080p.mkv", false, nil, 900000000)
				if !p.Submit(t.Context(), IngestItem{Validated: v}) {
					return
				}
				submitted.Add(1)
			}
		}()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		require.Equal(t, 4, int(submitted.Load()))
		require.Empty(t, p.retries)
		require.Zero(t, recovered.Load())
		require.GreaterOrEqual(t, int(proc.probes.Load()), 2)
		require.LessOrEqual(t, int(proc.probes.Load()), 16)
		proc.online.Store(true)
		time.Sleep(31 * time.Second)
		synctest.Wait()
		require.Equal(t, 12, int(submitted.Load()))
		require.Equal(t, 12, int(recovered.Load()))
		require.Empty(t, p.retries)
	})
}

func TestWorkerFlushesFullTimedAndFinalBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		proc := &stubProcessor{failBatch: errors.New("synthetic outage")}
		cfg := NewDefaultConfig()
		cfg.Mode, cfg.Workers, cfg.BatchSize, cfg.BatchLinger = ModeMappedOnly, 1, 3, 100*time.Millisecond
		p := NewPipeline(PipelineParams{Config: cfg, Processor: proc, Metrics: NewMetrics()})
		p.Start(t.Context())
		submit := func(n uint64) {
			v := makeValidatedTorrent(n, "Synthetic.Orbit.2025.1080p.mkv", false, nil, 900000000)
			require.True(t, p.Submit(t.Context(), IngestItem{Validated: v}))
			synctest.Wait()
		}
		submit(1)
		time.Sleep(75 * time.Millisecond)
		submit(2)
		require.Zero(t, int(proc.calls.Load()))
		time.Sleep(26 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, 1, int(proc.calls.Load()))
		submit(3)
		submit(4)
		submit(5)
		require.Equal(t, 2, int(proc.calls.Load()))
		submit(6)
		p.Stop()
		require.Equal(t, 3, int(proc.calls.Load()))
		require.Len(t, p.retries, 6)
	})
}

func TestStage1CSAMExclusionObservesBlocklistAndSkipsTelemetry(t *testing.T) {
	tapDir := t.TempDir()
	nc, err := negcache.Open(negcache.Config{Enabled: true, MaxEntries: 16_384}, negcache.NewMetrics())
	require.NoError(t, err)
	defer func() { require.NoError(t, nc.Close()) }()

	csamMgr := &stubCSAM{}
	v1Item := makeValidatedTorrent(501, "Synthetic.Obfuscated.Case.2026.mkv", false, nil, 900_000_000)

	v2Raw := [32]byte{0x99, 0x88, 0x77, 0x66}
	v2Hash := protocol.InfoHashV2(v2Raw)
	v2Item := makeValidatedTorrent(502, "Synthetic.Obfuscated.V2.2026.mkv", false, nil, 900_000_000)
	v2Item.Identities = protocol.TorrentIdentities{V2: &v2Hash}

	hybV1 := protocol.InfoHashV1(protocol.ID{0x12, 0x34, 0x56})
	hybV2 := protocol.InfoHashV2([32]byte{0xaa, 0xbb, 0xcc, 31: 0xdd})
	hybridItem := makeValidatedTorrent(503, "Synthetic.Obfuscated.Hybrid.2026.mkv", false, nil, 900_000_000)
	hybridItem.Identities = protocol.TorrentIdentities{V1: &hybV1, V2: &hybV2}

	unavailItem := makeValidatedTorrent(504, "Synthetic.Unavailable.Check.2026.mkv", false, nil, 900_000_000)
	safeSpaceItem := makeValidatedTorrent(505, "Synthetic.SafeSpace.Check.2026.mkv", false, nil, 900_000_000)
	suspectedItem := makeValidatedTorrent(506, "Synthetic.Suspected.Tag.2026.mkv", false, nil, 900_000_000)
	scopeItem := makeValidatedTorrent(507, "Synthetic.ScopeExcluded.2026.mkv", false, nil, 900_000_000)

	proc := &stubProcessor{
		target: ProcessorTarget{Contract: v2.Contract},
		fn: func(j v1.Job) (v1.Result, error) {
			reason := "owner_scope_excluded"
			switch {
			case strings.Contains(j.Input.Name, "Obfuscated.Case"):
				reason = "csam_exploitation"
			case strings.Contains(j.Input.Name, "Obfuscated.V2"):
				reason = "underage_sexual_content"
			case strings.Contains(j.Input.Name, "Obfuscated.Hybrid"):
				reason = "csam"
			case strings.Contains(j.Input.Name, "Unavailable.Check"):
				reason = "csam_check_unavailable"
			case strings.Contains(j.Input.Name, "SafeSpace.Check"):
				reason = "csam: safe"
			case strings.Contains(j.Input.Name, "Suspected.Tag"):
				reason = "suspected_csam"
			}
			return v1.Result{
				Binding:  j.Binding,
				Outcome:  v1.Excluded,
				Proposal: &v1.Proposal{Exclusion: &v1.Exclusion{Reason: reason, Scope: "publication"}},
			}, nil
		},
	}

	pipe := NewPipeline(PipelineParams{
		Config: Config{
			Mode:                 ModeMappedOnly,
			AllowedMediaFamilies: []string{"video"},
			BatchSize:            16,
			TelemetrySinkDir:     tapDir,
			TelemetryMaxBytes:    10 * 1024 * 1024,
		},
		CsamBlocklist: csamMgr,
		NegCache:      nc,
		Processor:     proc,
		Metrics:       NewMetrics(),
	})

	outs := pipe.ProcessBatchImmediate(context.Background(), []IngestItem{
		{Validated: v1Item},
		{Validated: v2Item},
		{Validated: hybridItem},
		{Validated: unavailItem},
		{Validated: safeSpaceItem},
		{Validated: suspectedItem},
		{Validated: scopeItem},
	})
	require.Len(t, outs, 7)

	// Canonical CSAM codes map to ReasonCSAM.
	require.Equal(t, negcache.ReasonCSAM, outs[0].Reason)
	require.Equal(t, "csam_content", outs[0].Detail)
	require.Equal(t, negcache.ReasonCSAM, outs[1].Reason)
	require.Equal(t, negcache.ReasonCSAM, outs[2].Reason)

	// Non-canonical operational/error/freeform reasons MUST NOT trigger ReasonCSAM or Observe.
	require.Equal(t, negcache.ReasonScopeExcluded, outs[3].Reason)
	require.Equal(t, negcache.ReasonScopeExcluded, outs[4].Reason)
	require.Equal(t, negcache.ReasonScopeExcluded, outs[5].Reason)
	require.Equal(t, negcache.ReasonScopeExcluded, outs[6].Reason)

	// Canonical CSAM exclusions observe v1, pure-v2 (+ wire), and all 3 hybrid identities.
	require.Len(t, csamMgr.observed, 3)
	require.Equal(t, "admission_processor", csamMgr.observed[0].source)
	require.True(t, csamMgr.IsBlocked(v1Item.Identities.Canonical()))
	require.True(t, csamMgr.IsBlocked(v2Hash))
	require.True(t, csamMgr.IsBlocked(protocol.InfoHashV1(v2Hash.WireID())))
	require.True(t, csamMgr.IsBlocked(hybV1))
	require.True(t, csamMgr.IsBlocked(hybV2))
	require.True(t, csamMgr.IsBlocked(protocol.InfoHashV1(hybV2.WireID())))
	require.False(t, csamMgr.IsBlocked(unavailItem.Identities.Canonical()))
	require.False(t, csamMgr.IsBlocked(safeSpaceItem.Identities.Canonical()))
	require.False(t, csamMgr.IsBlocked(suspectedItem.Identities.Canonical()))
	require.False(t, csamMgr.IsBlocked(scopeItem.Identities.Canonical()))

	// NegCache MUST NOT store ReasonCSAM slots on disk (CSAM enforcement lives
	// solely in the one-way double-hash csamblocklist store).
	now := time.Now().Add(time.Second)
	for _, h := range []protocol.InfoHash{v2Hash, protocol.InfoHashV1(v2Hash.WireID()), hybV1, hybV2, protocol.InfoHashV1(hybV2.WireID())} {
		_, hit := nc.Contains(h, now)
		require.False(t, hit, "ReasonCSAM must not be persisted in negcache")
	}

	// Telemetry tap must suppress BOTH canonical CSAM exclusions AND freeform CSAM-mentioning reasons,
	// while preserving ordinary non-CSAM scope exclusions.
	pipe.Stop()
	files, err := os.ReadDir(tapDir)
	require.NoError(t, err)
	require.NotEmpty(t, files)
	rawTap, err := os.ReadFile(filepath.Join(tapDir, files[0].Name()))
	require.NoError(t, err)
	tapText := string(rawTap)
	require.NotContains(t, tapText, "Obfuscated.Case")
	require.NotContains(t, tapText, "Obfuscated.V2")
	require.NotContains(t, tapText, "Obfuscated.Hybrid")
	require.NotContains(t, tapText, "Suspected.Tag")
	require.NotContains(t, tapText, "Unavailable.Check")
	require.NotContains(t, tapText, "SafeSpace.Check")
	require.NotContains(t, tapText, v1Item.Identities.Canonical().String())
	require.NotContains(t, tapText, v2Hash.String())
	require.NotContains(t, tapText, hybV1.String())
	require.NotContains(t, tapText, hybV2.String())
	require.Contains(t, tapText, "ScopeExcluded.2026")
}

func TestAdmissionOfATorrentWithOnlyAV2Hash(t *testing.T) {
	hash := protocol.InfoHashV2([32]byte{0x51, 0x52, 0x53, 31: 0x54})
	item := makeValidatedTorrent(601, "Synthetic.Orbit.1999.1080p.BluRay.x264-GRP.mkv", false, nil, 4_000_000_000)
	item.Identities = protocol.TorrentIdentities{V2: &hash}

	var jobs []v1.Job
	proc := &stubProcessor{target: ProcessorTarget{Contract: v1.Contract}, fn: func(j v1.Job) (v1.Result, error) {
		jobs = append(jobs, j)
		return v1.Result{
			Binding: j.Binding,
			Outcome: v1.Completed,
			Proposal: &v1.Proposal{
				ContentType: "movie",
				Language:    &v1.LanguageClaim{Audio: []string{"en"}, Evidence: "metadata_claim"},
			},
			Trace: json.RawMessage(`{"audio_language":"english","anime":false}`),
		}, nil
	}}
	committer := &stubCommitter{}
	pipe := NewPipeline(PipelineParams{
		Config:              Config{Mode: ModeMappedOnly, AllowedMediaFamilies: []string{"video"}, BatchSize: 16},
		RequireEnglishAudio: true,
		Processor:           proc,
		Mapper: &VideoCatalogMapper{Local: stubLocalSearch{byTitle: map[string]model.Content{
			"synthetic orbit": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "601", Title: "Synthetic Orbit", ReleaseYear: 1999},
		}}},
		Committer: committer,
		Metrics:   NewMetrics(),
	})

	// A processor that speaks only v1 never receives the hash, and asking it again would not help.
	outs := pipe.ProcessBatchImmediate(t.Context(), []IngestItem{{Validated: item}})
	require.Equal(t, "processor_missing_v2_identity", outs[0].Detail)
	require.True(t, outs[0].Deferred)
	require.Empty(t, jobs)
	require.Empty(t, pipe.retries)

	proc.target.Contract = v2.Contract
	known := makeValidatedTorrent(602, "Synthetic.Orbit.1999.720p.BluRay.x264-GRP.mkv", false, nil, 2_000_000_000)
	outs = pipe.ProcessBatchImmediate(t.Context(), []IngestItem{{Validated: item}, {Validated: known}})
	require.True(t, outs[0].Admitted, outs[0].Detail)
	require.True(t, outs[1].Admitted, outs[1].Detail)
	require.Equal(t, hash, committer.committed[0].Identity)
	require.Len(t, jobs, 2)
	require.Equal(t, v2.Contract, jobs[0].Contract)
	require.Equal(t, hash.String(), jobs[0].Input.InfoHash)
	require.Equal(t, v1.Contract, jobs[1].Contract, "the batch call exists only in v1")
}
