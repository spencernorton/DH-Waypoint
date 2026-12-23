package admission

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	mi "github.com/anacrolix/torrent/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

func TestEvaluateStage0IndependentMultiFamilyIsolation(t *testing.T) {
	allNonPC := []string{processors.FamilyVideo, processors.FamilyBook, processors.FamilyGameROM}

	// 1. Strict book family admits EPUB/PDF/AZW3/MOBI (+ .opf sidecar), rejects archives/comics/executables.
	ebookValid := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.Novel.2026",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
		"files": []any{
			map[string]any{"length": int64(12000), "path": []any{"Synthetic.Novel.epub"}},
			map[string]any{"length": int64(1000), "path": []any{"metadata.opf"}},
			map[string]any{"length": int64(500), "path": []any{"cover.jpg"}},
		},
	})
	resBook := EvaluateStage0(ebookValid, nil, nil, nil, allNonPC)
	require.True(t, resBook.Allowed, resBook.Detail)
	require.Equal(t, []string{processors.FamilyBook}, resBook.MatchedFamilies)
	require.Equal(t, int64(3), resBook.FullFileSummary.TotalFiles)
	require.Equal(t, int64(0), resBook.FullFileSummary.CarrierCount)
	require.Equal(t, int64(0), resBook.FullFileSummary.HardDropperCount)
	require.Equal(t, processors.Stage0ScannerVersion, resBook.FullFileSummary.ScannerVersion)

	for _, blockedBook := range []string{"Comic.Issue.01.cbz", "Comic.Issue.01.cbr", "Books.Bundle.zip", "Books.Bundle.rar", "Reader.Setup.exe"} {
		v := parseRawV1Info(t, map[string]any{
			"name":         blockedBook,
			"length":       int64(16384),
			"piece length": int64(16384),
			"pieces":       string(make([]byte, 20)),
		})
		r := EvaluateStage0(v, nil, nil, nil, []string{processors.FamilyBook})
		require.False(t, r.Allowed, "book family must reject %s", blockedBook)
	}

	// 2. Console ROM family admits console-exclusive formats ONLY, holds raw .iso/.bin, rejects ALL host carriers.
	romValid := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.Switch.Title.v0",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
		"files": []any{
			map[string]any{"length": int64(15000), "path": []any{"Synthetic.Title.nsp"}},
			map[string]any{"length": int64(500), "path": []any{"info.nfo"}},
		},
	})
	resROM := EvaluateStage0(romValid, nil, nil, nil, allNonPC)
	require.True(t, resROM.Allowed, resROM.Detail)
	require.Equal(t, []string{processors.FamilyGameROM}, resROM.MatchedFamilies)

	for _, heldROM := range []string{"Console.Disc.iso", "Console.Track.bin", "Console.ROM.zip"} {
		v := parseRawV1Info(t, map[string]any{
			"name":         heldROM,
			"length":       int64(16384),
			"piece length": int64(16384),
			"pieces":       string(make([]byte, 20)),
		})
		r := EvaluateStage0(v, nil, nil, nil, []string{processors.FamilyGameROM})
		require.False(t, r.Allowed, "game_rom must hold/reject %s", heldROM)
	}

	romWithHostExe := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.ROM.With.Payload",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
		"files": []any{
			map[string]any{"length": int64(15000), "path": []any{"Synthetic.Title.nsp"}},
			map[string]any{"length": int64(500), "path": []any{"emulator_patch.exe"}},
		},
	})
	rExe := EvaluateStage0(romWithHostExe, nil, nil, nil, allNonPC)
	require.False(t, rExe.Allowed)
	require.Equal(t, negcache.ReasonUnsafePayload, rExe.Reason)

	// 3. Cross-family isolation: mixing video + ROM fails BOTH video and game_rom!
	mixedVideoROM := parseRawV1Info(t, map[string]any{
		"name":         "Mixed.Video.And.ROM",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
		"files": []any{
			map[string]any{"length": int64(12000), "path": []any{"Movie.2026.mkv"}},
			map[string]any{"length": int64(4000), "path": []any{"Game.nsp"}},
		},
	})
	rMixed := EvaluateStage0(mixedVideoROM, nil, nil, nil, allNonPC)
	require.False(t, rMixed.Allowed, "enabling multiple families must never OR extensions across families")
	require.Equal(t, negcache.ReasonNoAllowedMedia, rMixed.Reason)

	// 4. Opt-in game_pc profile: admits clean PC game layout, blocks hard droppers & dominant-video+carrier lures.
	pcGame := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.PC.Game.Repack",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
		"files": []any{
			map[string]any{"length": int64(10000), "path": []any{"fg-01.bin"}},
			map[string]any{"length": int64(5000), "path": []any{"setup.exe"}},
			map[string]any{"length": int64(500), "path": []any{"index.d.ts"}}, // tiny .ts must NOT inflate MaxVideoBytes
		},
	})
	resPC := EvaluateStage0(pcGame, nil, nil, nil, []string{processors.FamilyVideo, processors.FamilyGamePC})
	require.True(t, resPC.Allowed, resPC.Detail)
	require.Equal(t, []string{processors.FamilyGamePC}, resPC.MatchedFamilies)
	require.Equal(t, int64(1), resPC.FullFileSummary.CarrierCount)
	require.Equal(t, int64(0), resPC.FullFileSummary.MaxVideoBytes, "tiny TypeScript .ts must not count as video")

	pcDropper := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.PC.Game.Lure",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
		"files": []any{
			map[string]any{"length": int64(10000), "path": []any{"fg-01.bin"}},
			map[string]any{"length": int64(500), "path": []any{"Launch.lnk"}},
		},
	})
	resPCDropper := EvaluateStage0(pcDropper, nil, nil, nil, []string{processors.FamilyGamePC})
	require.False(t, resPCDropper.Allowed)
	require.Equal(t, negcache.ReasonUnsafePayload, resPCDropper.Reason)

	videoCarrierLure := parseRawV1Info(t, map[string]any{
		"name":         "Oppenheimer.2023.1080p",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
		"files": []any{
			map[string]any{"length": int64(12000), "path": []any{"Oppenheimer.2023.mkv"}},
			map[string]any{"length": int64(2000), "path": []any{"setup.exe"}},
			map[string]any{"length": int64(1000), "path": []any{"data.pak"}},
		},
	})
	resVidLure := EvaluateStage0(videoCarrierLure, nil, nil, nil, []string{processors.FamilyVideo, processors.FamilyGamePC})
	require.False(t, resVidLure.Allowed, "dominant-video + carrier lure must be blocked even when game_pc is enabled")
	require.Equal(t, negcache.ReasonUnsafePayload, resVidLure.Reason, "dominant-video + carrier lure must negcache as ReasonUnsafePayload")

	// P0-4 regression 1: multi-file split video (Ep1 + Ep2 > 50% totalSize) + carrier MUST fail game_pc.
	multiVidLure := parseRawV1Info(t, map[string]any{
		"name":         "Series.S01.Complete",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
		"files": []any{
			map[string]any{"length": int64(4000), "path": []any{"Ep1.mkv"}},
			map[string]any{"length": int64(4000), "path": []any{"Ep2.mkv"}},
			map[string]any{"length": int64(100), "path": []any{"Codec_Setup.exe"}},
		},
	})
	resMultiVid := EvaluateStage0(multiVidLure, nil, nil, nil, []string{processors.FamilyVideo, processors.FamilyGamePC})
	require.False(t, resMultiVid.Allowed)
	require.Equal(t, negcache.ReasonUnsafePayload, resMultiVid.Reason)

	// P0-4 regression 2: dual-path alias hiding .mkv under path while path.utf-8 claims .dat MUST fail game_pc.
	dualPathLure := parseRawV1Info(t, map[string]any{
		"name":         "Movie.DualPath",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
		"files": []any{
			map[string]any{"length": int64(10000), "path": []any{"Movie.2026.mkv"}, "path.utf-8": []any{"Movie.2026.dat"}},
			map[string]any{"length": int64(1000), "path": []any{"setup.exe"}},
		},
	})
	resDual := EvaluateStage0(dualPathLure, nil, nil, nil, []string{processors.FamilyVideo, processors.FamilyGamePC})
	require.False(t, resDual.Allowed)
	require.Equal(t, negcache.ReasonUnsafePayload, resDual.Reason)

	// P0-4 regression 3: standalone non-game carriers (.docm, .ps1) MUST NOT match game_pc.
	for _, nonGameCarrier := range []string{"Invoice.docm", "Stealer.ps1", "Watch.url"} {
		v := parseRawV1Info(t, map[string]any{
			"name":         nonGameCarrier,
			"length":       int64(16384),
			"piece length": int64(16384),
			"pieces":       string(make([]byte, 20)),
		})
		r := EvaluateStage0(v, nil, nil, nil, []string{processors.FamilyGamePC})
		require.False(t, r.Allowed, "non-game carrier %s must not pass game_pc", nonGameCarrier)
	}

	// P0-4 regression 4: hybrid v1 layout hiding trojan.exe in raw path behind clean v2 readme.txt.
	rootData := sha256.Sum256([]byte("fg-01.bin"))
	rootTxt := sha256.Sum256([]byte("readme.txt"))
	hybridDict := map[string]any{
		"name":         "Synthetic.Hybrid.PC.Game",
		"meta version": int64(2),
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 40)),
		"files": []any{
			map[string]any{"length": int64(10000), "path": []any{"fg-01.bin"}},
			map[string]any{"length": int64(6384), "attr": "p", "path": []any{".pad", "6384"}},
			map[string]any{"length": int64(2000), "path": []any{"trojan.exe"}, "path.utf-8": []any{"readme.txt"}},
		},
		"file tree": map[string]any{
			"fg-01.bin": map[string]any{
				"": map[string]any{"length": int64(10000), "pieces root": string(rootData[:])},
			},
			"readme.txt": map[string]any{
				"": map[string]any{"length": int64(2000), "pieces root": string(rootTxt[:])},
			},
		},
	}
	rawHybrid, err := bencode.Marshal(hybridDict)
	require.NoError(t, err)
	hybridValidated, err := metainfo.ParseInfoBytes(protocol.InfoHashV2(sha256.Sum256(rawHybrid)), rawHybrid)
	require.NoError(t, err)
	resHybrid := EvaluateStage0(hybridValidated, nil, nil, nil, []string{processors.FamilyGamePC})
	require.True(t, resHybrid.Allowed)
	require.Equal(t, int64(1), resHybrid.FullFileSummary.CarrierCount, "hybrid v1 executable must be counted in FullFileSummary.CarrierCount")
}

type capturingProcCaller struct {
	target   ProcessorTarget
	res      v1.Result
	lastJobs []v1.Job
}

func (c *capturingProcCaller) ActiveProcessor(context.Context) (ProcessorTarget, error) {
	return c.target, nil
}

func (c *capturingProcCaller) ProcessBatch(_ context.Context, _ ProcessorTarget, jobs []v1.Job) ([]processors.BatchOutcome, error) {
	c.lastJobs = append([]v1.Job(nil), jobs...)
	out := make([]processors.BatchOutcome, len(jobs))
	for i, j := range jobs {
		r := c.res
		r.Contract = j.Contract
		r.JobID = j.JobID
		r.Processor = j.Processor
		out[i] = processors.BatchOutcome{Result: r}
	}
	return out, nil
}

type recordingCommitter struct {
	committed []AdmittedRelease
}

func (r *recordingCommitter) CommitMapped(_ context.Context, rel AdmittedRelease) error {
	r.committed = append(r.committed, rel)
	return nil
}

type staticMapper struct {
	content model.Content
}

func (s staticMapper) Map(_ context.Context, _ MapCandidate) (MappedResult, error) {
	return MappedResult{Content: s.content, Strategy: "synthetic_test"}, nil
}

func TestStage1FullFileSummaryCapabilityHandshakeAndGamePersistence(t *testing.T) {
	// Build a 300-file console ROM release (> default 256 saveFilesThreshold).
	romFiles := make([]mi.FileInfo, 0, 300)
	for i := range 300 {
		romFiles = append(romFiles, mi.FileInfo{
			Path:   []string{fmt.Sprintf("rom_%03d.nsp", i)},
			Length: 4096,
		})
	}
	romValidated := makeValidatedTorrent(77, "Synthetic.ROM.Collection", false, romFiles, 0)

	completedGame := v1.Result{
		Outcome: v1.Completed,
		Proposal: &v1.Proposal{
			ContentType: "game",
		},
	}

	// 1. Processor WITHOUT full_file_summary_v1 MUST fail closed on game_rom (and >256 file releases).
	legacyProc := &capturingProcCaller{
		target: ProcessorTarget{
			ID:           "legacy-proc",
			Identity:     v1.Identity{ID: "legacy-proc", Version: "1.0.0", ModelVersion: "1.0.0", PolicyVersion: "1.0.0", ArtifactDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			Capabilities: []v1.Stage{v1.Classify, v1.Policy},
		},
		res: completedGame,
	}
	cfg := NewDefaultConfig()
	cfg.Mode = ModeMappedOnly
	cfg.AllowedMediaFamilies = []string{processors.FamilyVideo, processors.FamilyGameROM}
	cfg.AllowedContentTypes = []string{"movie", "tv_show", "game"}

	pipeLegacy := NewPipeline(PipelineParams{
		Config:             cfg,
		Processor:          legacyProc,
		Mapper:             &CompositeCatalogMapper{Game: staticMapper{content: model.Content{Type: model.ContentTypeGame, Source: "igdb", ID: "12345", Title: "Synthetic Game"}}},
		Committer:          &recordingCommitter{},
		Metrics:            NewMetrics(),
		SaveFilesThreshold: 256,
	})
	outLegacy := pipeLegacy.ProcessBatchImmediate(t.Context(), []IngestItem{{Validated: romValidated}})
	require.Len(t, outLegacy, 1)
	require.False(t, outLegacy[0].Admitted)
	require.True(t, outLegacy[0].Deferred)
	require.Equal(t, "processor_missing_full_file_summary_v1", outLegacy[0].Detail)
	require.Empty(t, legacyProc.lastJobs, "legacy processor must not be called when full_file_summary_v1 is required")

	// 2. Processor WITH full_file_summary_v1 receives full summary, persists all 300 files (>256),
	//    and commits with ApprovedFamily="game_rom" and Audience=AudienceMemberOnly.
	modernProc := &capturingProcCaller{
		target: ProcessorTarget{
			ID:           "modern-proc",
			Identity:     v1.Identity{ID: "modern-proc", Version: "2.0.0", ModelVersion: "2.0.0", PolicyVersion: "2.0.0", ArtifactDigest: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			Capabilities: []v1.Stage{v1.Classify, v1.Policy},
			Features:     []string{v1.FeatureFullFileSummaryV1},
		},
		res: completedGame,
	}
	committer := &recordingCommitter{}
	pipeModern := NewPipeline(PipelineParams{
		Config:             cfg,
		Processor:          modernProc,
		Mapper:             &CompositeCatalogMapper{Game: staticMapper{content: model.Content{Type: model.ContentTypeGame, Source: "igdb", ID: "12345", Title: "Synthetic Game"}}},
		Committer:          committer,
		Metrics:            NewMetrics(),
		SaveFilesThreshold: 256,
	})
	outModern := pipeModern.ProcessBatchImmediate(t.Context(), []IngestItem{{Validated: romValidated}})
	require.Len(t, outModern, 1)
	require.True(t, outModern[0].Admitted, outModern[0].Detail)
	require.Len(t, modernProc.lastJobs, 1)
	require.NotNil(t, modernProc.lastJobs[0].Input.FullFileSummary)
	require.Equal(t, int64(300), modernProc.lastJobs[0].Input.FullFileSummary.TotalFiles)
	require.NoError(t, modernProc.lastJobs[0].Validate())

	require.Len(t, committer.committed, 1)
	rel := committer.committed[0]
	require.Equal(t, processors.FamilyGameROM, rel.ApprovedFamily)
	require.Equal(t, serving.AudienceMemberOnly, rel.Audience)
	require.Len(t, rel.Torrent.Files, 300, "admitted game release must persist full file list beyond 256")
	require.Equal(t, model.FilesStatusMulti, rel.Torrent.FilesStatus)

	// 3. Stage 1 family-mismatch check: book payload classified as movie must be rejected.
	bookValidated := makeValidatedTorrent(78, "Synthetic.Book.2026.epub", false, nil, 16384)
	cfgBook := NewDefaultConfig()
	cfgBook.Mode = ModeMappedOnly
	cfgBook.AllowedMediaFamilies = []string{processors.FamilyVideo, processors.FamilyBook}
	cfgBook.AllowedContentTypes = []string{"movie", "tv_show", "ebook"}
	mismatchProc := &capturingProcCaller{
		target: modernProc.target,
		res: v1.Result{
			Outcome:  v1.Completed,
			Proposal: &v1.Proposal{ContentType: "movie"},
			Trace:    json.RawMessage(`{"audio_language":"english"}`),
		},
	}
	pipeMismatch := NewPipeline(PipelineParams{
		Config:    cfgBook,
		Processor: mismatchProc,
		Mapper:    &CompositeCatalogMapper{},
		Committer: &recordingCommitter{},
		Metrics:   NewMetrics(),
	})
	outMismatch := pipeMismatch.ProcessBatchImmediate(t.Context(), []IngestItem{{Validated: bookValidated}})
	require.False(t, outMismatch[0].Admitted)
	require.Equal(t, "family_mismatch", outMismatch[0].Detail)

	// 4. P2-3: Non-video Stage 2b adult guard blocks adult catalog entries for book/game_rom.
	curStore := curation.NewStore(nil, nil, nil)
	adultBookPipe := NewPipeline(PipelineParams{
		Config:    cfgBook,
		Curation:  curStore,
		Processor: &capturingProcCaller{target: modernProc.target, res: v1.Result{Outcome: v1.Completed, Proposal: &v1.Proposal{ContentType: "ebook"}}},
		Mapper: &CompositeCatalogMapper{
			Book: staticMapper{content: model.Content{Type: model.ContentTypeEbook, Source: "openlibrary", ID: "OL999W", Title: "Clean Title", Adult: model.NewNullBool(true)}},
		},
		Committer: &recordingCommitter{},
		Metrics:   NewMetrics(),
	})
	outAdultBook := adultBookPipe.ProcessBatchImmediate(t.Context(), []IngestItem{{Validated: bookValidated}})
	require.False(t, outAdultBook[0].Admitted)
	require.Equal(t, negcache.ReasonAdult, outAdultBook[0].Reason)
	require.Equal(t, "curation_content_adult", outAdultBook[0].Detail)

	// 5. P2-4: game_pc without an origin-pin verifier fails closed cleanly at Stage 1 instead of burning commit retries.
	pcValidated := makeValidatedTorrent(79, "Synthetic.PC.Game", false, []mi.FileInfo{
		{Path: []string{"fg-01.bin"}, Length: 12000},
		{Path: []string{"setup.exe"}, Length: 4000},
	}, 0)
	cfgPC := NewDefaultConfig()
	cfgPC.Mode = ModeMappedOnly
	cfgPC.AllowedMediaFamilies = []string{processors.FamilyGamePC}
	cfgPC.AllowedContentTypes = []string{"game"}
	pcPipe := NewPipeline(PipelineParams{
		Config:    cfgPC,
		Processor: modernProc,
		Mapper:    &CompositeCatalogMapper{Game: staticMapper{content: model.Content{Type: model.ContentTypeGame, Source: "igdb", ID: "555", Title: "Synthetic PC"}}},
		Committer: &recordingCommitter{},
		Metrics:   NewMetrics(),
	})
	outPC := pcPipe.ProcessBatchImmediate(t.Context(), []IngestItem{{Validated: pcValidated}})
	require.False(t, outPC[0].Admitted)
	require.False(t, outPC[0].Deferred)
	require.Equal(t, "missing_origin_pin_verifier", outPC[0].Detail)
}

func TestCompositeCatalogMapperRoutesAndFailsClosed(t *testing.T) {
	bookMapper := staticMapper{content: model.Content{Type: model.ContentTypeEbook, Source: "openlibrary", ID: "OL123W", Title: "Synthetic Book"}}
	cm := &CompositeCatalogMapper{Book: bookMapper}

	got, err := cm.Map(t.Context(), MapCandidate{ContentType: model.ContentTypeEbook})
	require.NoError(t, err)
	require.Equal(t, "OL123W", got.Content.ID)

	_, err = cm.Map(t.Context(), MapCandidate{ContentType: model.ContentTypeMovie})
	require.ErrorIs(t, err, ErrFamilyMapperUnconfigured)

	_, err = cm.Map(t.Context(), MapCandidate{ContentType: model.ContentTypeGame})
	require.ErrorIs(t, err, ErrFamilyMapperUnconfigured)
}
