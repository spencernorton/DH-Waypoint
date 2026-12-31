package admission

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	mi "github.com/anacrolix/torrent/metainfo"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

func readSamples(t *testing.T, dir string) []refusalSample {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "ingest-*.jsonl"))
	require.NoError(t, err)
	var out []refusalSample
	for _, name := range names {
		raw, err := os.ReadFile(name)
		require.NoError(t, err)
		for line := range strings.Lines(string(raw)) {
			var s refusalSample
			if json.Unmarshal([]byte(line), &s) == nil && s.Record == refusalSampleKind {
				out = append(out, s)
			}
		}
	}
	return out
}

// testRefusal is an invented refusal whose place in the background is known.
func testRefusal(n int, reason string) (metainfo.ValidatedInfo, TelemetryRecord) {
	name := fmt.Sprintf("Invented.Title.%d.mkv", n)
	return makeValidatedTorrent(uint64(n), name, false, nil, 1000), TelemetryRecord{
		Stage: "stage1", Outcome: "drop", Reason: reason, InfoHash: fmt.Sprintf("%040x", n), Name: name,
	}
}

func offer(s *refusalSampler, n int, reason string) {
	v, rec := testRefusal(n, reason)
	s.Offer(v, rec, func() bool { return true })
}

func countBackground(from, to int) (n int) {
	for i := from; i < to; i++ {
		if inRefusalBackground(refusalKey(fmt.Sprintf("%040x", i))) {
			n++
		}
	}
	return n
}

func strata(samples []refusalSample, reason string) map[string]int {
	out := map[string]int{}
	for _, s := range samples {
		if s.Reason == reason {
			out[s.SamplingStratum]++
		}
	}
	return out
}

func TestRefusalSamplingIsOffByDefault(t *testing.T) {
	cfg := NewDefaultConfig()
	require.False(t, cfg.TelemetrySampleRefusals)
	cfg.TelemetrySinkDir = t.TempDir()
	pipe := NewPipeline(PipelineParams{Config: cfg, Metrics: NewMetrics()})
	defer pipe.Stop()
	require.NotNil(t, pipe.tap)
	require.Nil(t, pipe.refusals)

	cfg.TelemetrySampleRefusals = true
	cfg.TelemetrySinkDir = ""
	off := NewPipeline(PipelineParams{Config: cfg, Metrics: NewMetrics()})
	defer off.Stop()
	require.Nil(t, off.tap)
	require.Nil(t, off.refusals)
}

func TestRefusalSamplingThroughThePipeline(t *testing.T) {
	dir := t.TempDir()
	manyFiles := make([]mi.FileInfo, 0, 402)
	for i := range 400 {
		manyFiles = append(manyFiles, mi.FileInfo{Path: []string{"Extras", fmt.Sprintf("note-%03d.pdf", 399-i)}, Length: int64(i + 1)})
	}
	// The attribute on the last file stops stage 0 before it counts any.
	manyFiles = append(manyFiles,
		mi.FileInfo{Path: []string{"Invented.Feature.mkv"}, Length: 900_000_000},
		mi.FileInfo{Path: []string{"Setup <a&b>.exe"}, Length: 7})
	manyFiles[len(manyFiles)-1].Attr = "x"

	early := makeValidatedTorrent(9001, "Invented.Early.Refusal", false, manyFiles, 0)
	private := makeValidatedTorrent(9002, "Invented.Private.exe", true, nil, 10)
	blocked := makeValidatedTorrent(9003, "Invented.Blocked.exe", false, nil, 10)
	ownerExcluded := makeValidatedTorrent(9004, "Invented.Owner.Excluded.mkv", false, nil, 1_000_000)
	lateBlocked := makeValidatedTorrent(9005, "Invented.Late.Block.2020.mkv", false, nil, 1_000_000)
	sensitive := makeValidatedTorrent(9006, "Invented.Sensitive.2020.mkv", false, nil, 1_000_000)
	foreign := makeValidatedTorrent(9007, "Invented.Foreign.2020.mkv", false, nil, 1_000_001)
	unmapped := makeValidatedTorrent(9008, "Formula.1.Invented.Race.2020.mkv", false, nil, 1_000_000)
	retried := makeValidatedTorrent(9009, "Invented.Not.Yet.Known.2020.1080p.mkv", false, nil, 1_000_000)
	audio := makeValidatedTorrent(9010, "Invented.Voyage.2020.1080p.mkv", false, nil, 1_000_000)

	csam := &stubCSAM{blocked: map[protocol.InfoHash]bool{blocked.Identities.Canonical(): true}}
	np, err := namepolicy.New(namepolicy.Config{Enabled: true, ExcludedInfoHashes: []string{ownerExcluded.Identities.Canonical().String()}})
	require.NoError(t, err)
	proc := &stubProcessor{fn: func(j v1.Job) (v1.Result, error) {
		res := englishMovieResult(0)
		res.Trace = json.RawMessage(`{"plugins":{"admission":{"admitted":true,"outcome":"admitted"},"incomplete_input":false,"policy2_hold":false}}`)

		switch {
		case strings.Contains(j.Input.Name, "Late.Block"):
			// The list changes while the processor answers.
			csam.mu.Lock()
			csam.blocked[lateBlocked.Identities.Canonical()] = true
			csam.mu.Unlock()
			res.Proposal.Language.Audio = []string{"fr"}
		case strings.Contains(j.Input.Name, "Opaque"):
			res = v1.Result{Outcome: v1.Excluded, Proposal: &v1.Proposal{Exclusion: &v1.Exclusion{Reason: "junk_or_malware"}}, Trace: json.RawMessage(`{"plugins":{"admission":{"admitted":false,"outcome":"excluded"},"incomplete_input":false,"policy2_hold":false}}`)}
		case strings.Contains(j.Input.Name, "Sensitive"):
			res = v1.Result{Outcome: v1.Excluded, Proposal: &v1.Proposal{Exclusion: &v1.Exclusion{Reason: "suspected_csam"}}}
		case strings.Contains(j.Input.Name, "Foreign"):
			res.Proposal.Language.Audio = []string{"fr"}
		}
		res.Binding = j.Binding
		return res, nil
	}}
	committer := &stubCommitter{failErr: &ReleaseAudioRejectedError{Verdict: "foreign"}}
	metrics := NewMetrics()
	pipe := NewPipeline(PipelineParams{
		Config:              Config{Mode: ModeMappedOnly, TelemetrySinkDir: dir, TelemetrySampleRefusals: true},
		RequireEnglishAudio: true,
		CsamBlocklist:       csam,
		NamePolicy:          np,
		Processor:           proc,
		Mapper: &VideoCatalogMapper{Local: stubLocalSearch{byTitle: map[string]model.Content{
			"invented voyage": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "1", Title: "Invented Voyage", ReleaseYear: 2020},
		}}},
		Committer: committer,
		Metrics:   metrics,
	})
	ctx := context.Background()
	var batch []IngestItem
	for _, v := range []metainfo.ValidatedInfo{early, private, blocked, ownerExcluded, lateBlocked, sensitive, foreign, unmapped, retried, audio} {
		batch = append(batch, IngestItem{Validated: v})
	}
	batch = append(batch, IngestItem{Validated: makeValidatedTorrent(9012, "Invented.Opaque.2020.mkv", false, nil, 1_000_000)})
	outs := pipe.ProcessBatchImmediate(ctx, batch)
	require.Equal(t, "unmapped_retry_queued", outs[8].Detail)
	require.Equal(t, "release_audio_rejected", outs[9].Detail)

	// The same torrent is now accepted, which adds nothing.
	committer.failErr = nil
	accepted := makeValidatedTorrent(9011, "Invented.Voyage.2020.720p.mkv", false, nil, 1_000_000)
	require.True(t, pipe.ProcessBatchImmediate(ctx, []IngestItem{{Validated: accepted}})[0].Admitted)
	pipe.Stop()

	got := map[string]refusalSample{}
	for _, s := range readSamples(t, dir) {
		got[s.InfoHash] = s
		require.Equal(t, "drop", s.Outcome)
		require.True(t, s.FilesComplete)
		require.Equal(t, fmt.Sprintf("%016x", refusalKey(s.InfoHash)), s.SamplingHash)
		require.Contains(t, []string{stratumBackground, stratumReasonQuota}, s.SamplingStratum)
	}
	want := map[string][2]string{
		early.Identities.Canonical().String():    {"stage0", "unsafe_file_attributes"},
		foreign.Identities.Canonical().String():  {"stage1", "non_english_audio"},
		unmapped.Identities.Canonical().String(): {"stage2", "unmapped"},
		audio.Identities.Canonical().String():    {"stage3", "release_audio_rejected"},
	}
	require.Len(t, got, len(want), "%v", got)
	for hash, w := range want {
		require.Equal(t, w, [2]string{got[hash].Stage, got[hash].Reason})
	}
	require.Equal(t, float64(len(want)), testutil.ToFloat64(metrics.tapWritten))
	require.Zero(t, testutil.ToFloat64(metrics.tapDropped))

	s := got[early.Identities.Canonical().String()]
	require.False(t, s.SingleFile)
	require.Equal(t, len(manyFiles), s.FilesCount)
	require.Len(t, s.Files, len(manyFiles))
	var total int64
	for i, f := range manyFiles {
		require.Equal(t, SampledFile{Path: strings.Join(f.Path, "/"), Size: f.Length}, s.Files[i])
		total += f.Length
	}
	require.Equal(t, total, s.Size)

	s = got[foreign.Identities.Canonical().String()]
	require.True(t, s.SingleFile)
	require.Equal(t, []SampledFile{{Path: "Invented.Foreign.2020.mkv", Size: 1_000_001}}, s.Files)
}

func TestRefusalSamplingLeavesOutTitlesTheOperatorBlocked(t *testing.T) {
	dir := t.TempDir()
	store := curation.NewStore(nil, nil, nil)
	policy := store.Current().Policy
	policy.BlockedTMDBIDs = []string{"4242"}
	_, err := store.SetInMemory(policy)
	require.NoError(t, err)
	refuse := func(id, language string) StageOutcome {
		res := englishMovieResult(0)
		res.Trace = json.RawMessage(`{"plugins":{"admission":{"admitted":true,"outcome":"admitted"},"incomplete_input":false,"policy2_hold":false}}`)
		pipe := NewPipeline(PipelineParams{
			Config:              Config{Mode: ModeMappedOnly, TelemetrySinkDir: dir, TelemetrySampleRefusals: true},
			RequireEnglishAudio: true,
			Curation:            store,
			Processor:           &stubProcessor{fn: func(j v1.Job) (v1.Result, error) { res.Binding = j.Binding; return res, nil }},
			Mapper: curationStubMapper{content: model.Content{
				Type: model.ContentTypeMovie, Source: model.SourceTmdb, ID: id, Title: "Invented Harbour",
				OriginalLanguage: model.ParseLanguage(language), VoteCount: model.NewNullUint(1000),
			}},
			Committer: &curationStubCommitter{},
			Metrics:   NewMetrics(),
		})
		defer pipe.Stop()
		return pipe.ProcessBatchImmediate(context.Background(), []IngestItem{makeCurationVideoItem("Invented.Harbour.2020.1080p", 77)})[0]
	}
	require.Equal(t, "curation_blocked_tmdb_id", refuse("4242", "en").Detail)
	require.Empty(t, readSamples(t, dir))
	require.Equal(t, "curation_foreign_no_english_dub", refuse("4243", "ko").Detail)
	samples := readSamples(t, dir)
	require.Len(t, samples, 1)
	require.Equal(t, "4243", samples[0].MappedID)
}

func TestRefusalQuotaSurvivesRestartsAndCoversRareReasons(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		start := func() *refusalSampler {
			s := newRefusalSampler(dir, 0, NewMetrics(), nil)
			synctest.Wait()
			return s
		}
		send := func(s *refusalSampler, from, to int, reason string) {
			for i := from; i < to; i++ {
				offer(s, i, reason)
				if i%500 == 0 {
					synctest.Wait()
				}
			}
			synctest.Wait()
		}

		s := start()
		send(s, 0, 5000, "common")
		send(s, 0, 40, "rare")
		s.Close()
		got := strata(readSamples(t, dir), "common")
		require.Equal(t, countBackground(0, 5000), got[stratumBackground])
		require.GreaterOrEqual(t, got[stratumBackground]+got[stratumReasonQuota], refusalReasonQuota)
		require.LessOrEqual(t, got[stratumReasonQuota], refusalReasonQuota)
		firstQuota := got[stratumReasonQuota]

		// A restart and nine more days add only the background; the rare reason
		// goes on until it has its 300, and a repeated torrent counts once.
		for day := range 9 {
			time.Sleep(24 * time.Hour)
			s = start()
			send(s, 5000*(day+1), 5000*(day+2), "common")
			send(s, 40*day, 40*(day+2), "rare")
			s.Close()
		}
		samples := readSamples(t, dir)
		got = strata(samples, "common")
		require.Equal(t, firstQuota, got[stratumReasonQuota])
		require.Equal(t, countBackground(0, 50_000), got[stratumBackground])
		distinct := map[string]bool{}
		for _, r := range samples {
			if r.Reason == "rare" {
				distinct[r.InfoHash] = true
			}
		}
		require.GreaterOrEqual(t, len(distinct), refusalReasonQuota)
		require.LessOrEqual(t, len(distinct), refusalReasonQuota+countBackground(0, 400))

		// Once the first samples have expired, the quota fills again.
		time.Sleep(40 * 24 * time.Hour)
		s = start()
		require.Empty(t, readSamples(t, dir))
		send(s, 90_000, 90_100, "common")
		s.Close()
		require.Len(t, readSamples(t, dir), 100)
	})
}

func TestRefusalSamplesExpireWhileIdleAndAtStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		ordinary := `{"observed_at":"2000-01-01T00:00:00Z","stage":"stage3","outcome":"admit"}` + "\n"
		day0 := filepath.Join(dir, "ingest-2000-01-01.jsonl")
		oldOrdinary := filepath.Join(dir, "ingest-1999-01-01.jsonl")
		unrelated := filepath.Join(dir, "ingest-1999-01-02.jsonl.gz")
		tornOld := filepath.Join(dir, "ingest-1999-01-03.jsonl")
		require.NoError(t, os.WriteFile(day0, []byte(ordinary), 0o600))
		require.NoError(t, os.WriteFile(oldOrdinary, []byte(ordinary), 0o600))
		require.NoError(t, os.WriteFile(unrelated, []byte("x"), 0o600))
		require.NoError(t, os.WriteFile(tornOld, []byte(`{"record":"refusal_sample_v1","observed_at":"1999`), 0o600))

		s := newRefusalSampler(dir, 0, NewMetrics(), nil)
		synctest.Wait()
		require.NoFileExists(t, tornOld, "startup removes expired samples, torn ones too")

		offer(s, 1, "late")
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		offer(s, 2, "late")
		synctest.Wait()
		require.Len(t, readSamples(t, dir), 2)

		// Nothing arrives from here on.
		time.Sleep(29*24*time.Hour - time.Second)
		synctest.Wait()
		require.Len(t, readSamples(t, dir), 2)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		left := readSamples(t, dir)
		require.Len(t, left, 1)
		require.Equal(t, fmt.Sprintf("%040x", 2), left[0].InfoHash)
		raw, err := os.ReadFile(day0)
		require.NoError(t, err)
		require.Equal(t, ordinary, string(raw), "ordinary records in the same file stay")

		time.Sleep(24 * time.Hour)
		synctest.Wait()
		require.Empty(t, readSamples(t, dir))
		require.NoFileExists(t, filepath.Join(dir, "ingest-2000-01-02.jsonl"))
		require.FileExists(t, oldOrdinary)
		require.FileExists(t, unrelated)
		s.Close()
	})
}

func TestRefusalSamplerRejectsUnsafeSinks(t *testing.T) {
	today := refusalFileName(utcDay(time.Now()))
	run := func(dir string) *Metrics {
		m := NewMetrics()
		s := newRefusalSampler(dir, 0, m, nil)
		offer(s, 1, "unsafe")
		s.Close()
		return m
	}
	for name, plant := range map[string]func(outside, path string) error{
		"symbolic link": os.Symlink,
		"hard link":     os.Link,
		"named pipe":    func(_, path string) error { return syscall.Mkfifo(path, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			dir, outside := t.TempDir(), filepath.Join(t.TempDir(), "outside")
			require.NoError(t, os.WriteFile(outside, []byte("untouched"), 0o600))
			require.NoError(t, plant(outside, filepath.Join(dir, today)))
			m := run(dir)
			require.Equal(t, 1.0, testutil.ToFloat64(m.tapDropped))
			require.Zero(t, testutil.ToFloat64(m.tapWritten))
			raw, err := os.ReadFile(outside)
			require.NoError(t, err)
			require.Equal(t, "untouched", string(raw))
		})
	}
	t.Run("link inside the sink", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Symlink("elsewhere", filepath.Join(dir, today)))
		require.Equal(t, 1.0, testutil.ToFloat64(run(dir).tapDropped))
		require.NoFileExists(t, filepath.Join(dir, "elsewhere"))
	})
	t.Run("directory is a link", func(t *testing.T) {
		target := t.TempDir()
		link := filepath.Join(t.TempDir(), "sink")
		require.NoError(t, os.Symlink(target, link))
		require.Equal(t, 1.0, testutil.ToFloat64(run(link+"/").tapDropped))
		entries, err := os.ReadDir(target)
		require.NoError(t, err)
		require.Empty(t, entries)
	})
	for _, name := range []string{"ingest-2000-1-01.jsonl", "ingest-2000-01-01.jsonl.bak", "ingest-2000-02-30.jsonl", "ingest-../../x.jsonl", "other.jsonl"} {
		_, ok := refusalFileDay(name)
		require.False(t, ok, name)
	}
}

func TestRefusalSamplerBackpressureNeverBlocksAndStaysBounded(t *testing.T) {
	// No writer runs, as if the disk had stalled.
	m := NewMetrics()
	s := &refusalSampler{metrics: m, ch: make(chan queuedRefusal, 8), groups: map[string]map[uint64]int64{}}
	for i := range 100 {
		if !inRefusalBackground(refusalKey(fmt.Sprintf("%040x", i))) {
			offer(s, i, "burst")
		}
	}
	require.Len(t, s.ch, 4, "a burst of one reason leaves room for the background sample")
	dropped := testutil.ToFloat64(m.tapDropped)
	require.Equal(t, float64(100-countBackground(0, 100)-4), dropped)

	background := 0
	for !inRefusalBackground(refusalKey(fmt.Sprintf("%040x", background))) {
		background++
	}
	offer(s, background, "burst")
	require.Len(t, s.ch, 5)

	// The file list counts towards the byte limit before it is copied.
	v, rec := testRefusal(background, "huge")
	deep := []string{strings.Repeat("d", 255), strings.Repeat("e", 255), strings.Repeat("f", 255)}
	v.Info.Files = make([]mi.FileInfo, metainfo.MaxFilesCount)
	for i := range v.Info.Files {
		v.Info.Files[i] = mi.FileInfo{Path: deep, Length: math.MaxInt64}
	}
	v.Files = v.Info.Files
	before := s.queuedBytes.Load()
	s.Offer(v, rec, func() bool { return true })
	require.Len(t, s.ch, 5)
	require.Equal(t, before, s.queuedBytes.Load())
	require.Equal(t, dropped+1, testutil.ToFloat64(m.tapDropped))

	// Two lists fit on their own but not together.
	v.Files = v.Files[:50_000]
	s.Offer(v, rec, func() bool { return true })
	require.Len(t, s.ch, 6)
	s.Offer(v, rec, func() bool { return true })
	require.Len(t, s.ch, 6)
	require.LessOrEqual(t, s.queuedBytes.Load(), int64(refusalQueueBytes))

	// Sizes that overflow stop at the maximum.
	var sample refusalSample
	sample.setFiles(v)
	require.Equal(t, int64(math.MaxInt64), sample.Size)
}

func TestRefusalSamplerKeepsTheByteLimitAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.bin"), make([]byte, 2000), 0o600))
	const limit = 6000
	for range 3 {
		s := newRefusalSampler(dir, limit, NewMetrics(), nil)
		for i := range 50 {
			offer(s, i, "capped")
		}
		s.Close()
	}
	var used int64
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		info, err := e.Info()
		require.NoError(t, err)
		used += info.Size()
	}
	require.NotEmpty(t, readSamples(t, dir))
	require.LessOrEqual(t, used, int64(limit))
}

func TestRefusalSamplerContinuesAfterATornLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		s := newRefusalSampler(dir, 0, NewMetrics(), nil)
		offer(s, 1, "torn")
		s.Close()
		path := filepath.Join(dir, "ingest-2000-01-01.jsonl")
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, append(raw, raw[:len(raw)-9]...), 0o600))

		s = newRefusalSampler(dir, 0, NewMetrics(), nil)
		synctest.Wait()
		offer(s, 1, "torn") // known from the first run
		offer(s, 3, "torn")
		s.Close()
		require.Len(t, readSamples(t, dir), 2)
	})
}

func TestRefusalSamplerConcurrentOffersAndClose(t *testing.T) {
	dir := t.TempDir()
	m := NewMetrics()
	s := newRefusalSampler(dir, 0, m, nil)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 500 {
				offer(s, g*500+i, fmt.Sprintf("reason-%d", i%3))
			}
		})
	}
	wg.Wait()
	s.Close()
	s.Close()
	offer(s, 1, "after close")
	require.Zero(t, s.queuedBytes.Load())
	require.Equal(t, float64(len(readSamples(t, dir))), testutil.ToFloat64(m.tapWritten))
}

func TestRefusalSamplerDoesNotAppendToSharedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, refusalFileName(utcDay(time.Now())))
	require.NoError(t, os.WriteFile(path, []byte("prior\n"), 0o600))
	require.NoError(t, os.Chmod(path, 0o640))
	m := NewMetrics()
	s := newRefusalSampler(dir, 0, m, nil)
	offer(s, 12, "shared")
	s.Close()
	require.Equal(t, 1.0, testutil.ToFloat64(m.tapDropped))
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "prior\n", string(b))
}

func TestRefusalTornLineCountsAgainstCap(t *testing.T) {
	dir := t.TempDir()
	day := utcDay(time.Now())
	path := filepath.Join(dir, refusalFileName(day))
	require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	r := refusalSample{Record: refusalSampleKind, SamplingStratum: stratumReasonQuota}
	b, err := json.Marshal(r)
	require.NoError(t, err)
	s := &refusalSampler{dir: dir, maxBytes: int64(len(b) + 2), bytes: 1}
	require.NoError(t, s.openRoot())
	defer s.root.Close()
	defer s.closeFile()
	require.ErrorIs(t, s.write(r, day), errSinkFull)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "x\n", string(data))
}

func TestRefusalFullQueueSkipsRescan(t *testing.T) {
	s := &refusalSampler{metrics: NewMetrics(), ch: make(chan queuedRefusal, 2)}
	s.ch <- queuedRefusal{}
	s.ch <- queuedRefusal{}
	called := false
	s.Offer(metainfo.ValidatedInfo{}, TelemetryRecord{}, func() bool { called = true; return true })
	require.False(t, called)
	require.Zero(t, s.queuedBytes.Load())
}

func TestRefusalRequiresPositiveInspectionEvidence(t *testing.T) {
	const denied = `{"plugins":{"admission":{"admitted":false,"outcome":"excluded"},"incomplete_input":false,"policy2_hold":false}}`
	const clean = `{"plugins":{"admission":{"admitted":true,"outcome":"admitted"},"incomplete_input":false,"policy2_hold":false}}`
	const unknown = `{"plugins":{"admission":{"admitted":false,"outcome":"abstained"},"incomplete_input":false,"policy2_hold":false}}`
	grant := strings.Replace(denied, `"plugins":{`, `"plugins":{"refusal_sample_allowed":true,`, 1)
	for _, reason := range []string{"owner_scope_excluded", "adult_content", "junk_or_malware", "policy_excluded"} {
		r := v1.Result{Outcome: v1.Excluded, Proposal: &v1.Proposal{Exclusion: &v1.Exclusion{Reason: reason}}}
		for _, trace := range []string{"", "{}", "not valid", denied, clean, unknown} {
			r.Trace = json.RawMessage(trace)
			require.False(t, refusalInspectionComplete(&r))
		}
		r.Trace = json.RawMessage(grant)
		require.True(t, refusalInspectionComplete(&r))
	}
	require.False(t, refusalInspectionComplete(nil))
	for _, tc := range []struct {
		outcome v1.Outcome
		trace   string
		want    bool
	}{
		{v1.Completed, clean, true}, {v1.Abstained, unknown, true},
		{v1.Completed, unknown, false}, {v1.Abstained, denied, false},
		{v1.Completed, denied, false}, {v1.Abstained, clean, false},
		{v1.Failed, grant, false}, {v1.Deferred, grant, false},
		{v1.Completed, strings.Replace(clean, `"incomplete_input":false`, `"incomplete_input":true`, 1), false},
		{v1.Completed, strings.Replace(clean, `"policy2_hold":false`, `"policy2_hold":true`, 1), false},
		{v1.Completed, strings.Replace(clean, `"policy2_hold":false`, `"policy2_hold":null`, 1), false},
		{v1.Completed, strings.Replace(clean, `"plugins":{`, `"plugins":{"refusal_sample_allowed":false,`, 1), false},
		{v1.Completed, strings.Replace(clean, `"plugins":{`, `"plugins":{"refusal_sample_allowed":null,`, 1), false},
		{v1.Completed, strings.Replace(clean, `"plugins":{`, `"plugins":{"refusal_sample_allowed":"true",`, 1), false},
	} {
		require.Equal(t, tc.want, refusalInspectionComplete(&v1.Result{Outcome: tc.outcome, Trace: json.RawMessage(tc.trace)}))
	}
}

func TestRefusalOmitsUninspectedFileListsAndMismatchedBindings(t *testing.T) {
	dir := t.TempDir()
	files := make([]mi.FileInfo, 257)
	for i := range files {
		files[i] = mi.FileInfo{Path: []string{fmt.Sprintf("Invented.Fjord.S01E%03d.mkv", i+1)}, Length: 90000000}
	}
	var inspected []bool
	proc := &stubProcessor{target: ProcessorTarget{Features: []string{v1.FeatureFullFileSummaryV1}}, fn: func(j v1.Job) (v1.Result, error) {
		inspected = append(inspected, j.Input.FilesComplete)
		res := englishMovieResult(0)
		res.Binding = j.Binding
		if strings.Contains(j.Input.Name, "Misbound") {
			res.Binding.JobID = "different"
		}
		res.Trace = json.RawMessage(`{"plugins":{"admission":{"admitted":true,"outcome":"admitted"},"incomplete_input":false,"policy2_hold":false}}`)
		res.Proposal.Language.Audio = []string{"fr"}
		return res, nil
	}}
	pipe := NewPipeline(PipelineParams{Config: Config{Mode: ModeMappedOnly, TelemetrySinkDir: dir, TelemetrySampleRefusals: true},
		RequireEnglishAudio: true, SaveFilesThreshold: 256, Processor: proc, Metrics: NewMetrics()})
	batch := []IngestItem{
		{Validated: makeValidatedTorrent(9200, "Invented.Fjord.S01", false, files, 0)},
		{Validated: makeValidatedTorrent(9201, "Invented.Misbound.2012.mkv", false, nil, 190000000)},
		{Validated: makeValidatedTorrent(9202, "Invented.Complete.2014.mkv", false, nil, 170000000)},
	}
	outcomes := pipe.ProcessBatchImmediate(context.Background(), batch)
	pipe.Stop()
	require.Equal(t, []bool{false, true, true}, inspected)
	for _, o := range outcomes {
		require.Equal(t, "non_english_audio", o.Detail)
	}
	records := readSamples(t, dir)
	require.Len(t, records, 1)
	require.Equal(t, batch[2].Validated.Identities.Canonical().String(), records[0].InfoHash)
}
