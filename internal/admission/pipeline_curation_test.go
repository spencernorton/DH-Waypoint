package admission

import (
	"context"
	"encoding/json"
	"testing"

	mi "github.com/anacrolix/torrent/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

type curationStubProcCaller struct {
	res v1.Result
}

func (s curationStubProcCaller) ActiveProcessor(context.Context) (ProcessorTarget, error) {
	return ProcessorTarget{ID: "armiger-ultra"}, nil
}

func (s curationStubProcCaller) ProcessBatch(_ context.Context, _ ProcessorTarget, jobs []v1.Job) ([]processors.BatchOutcome, error) {
	out := make([]processors.BatchOutcome, len(jobs))
	for i := range jobs {
		out[i] = processors.BatchOutcome{Result: s.res}
	}
	return out, nil
}

type curationStubMapper struct {
	content model.Content
}

func (m curationStubMapper) Map(_ context.Context, _ MapCandidate) (MappedResult, error) {
	return MappedResult{Content: m.content, Strategy: "go_local"}, nil
}

type curationStubCommitter struct {
	committed []AdmittedRelease
}

func (c *curationStubCommitter) CommitMapped(_ context.Context, rel AdmittedRelease) error {
	c.committed = append(c.committed, rel)
	return nil
}

func makeCurationVideoItem(name string, seed uint64) IngestItem {
	return IngestItem{
		Validated: makeValidatedTorrent(seed, name, false, []mi.FileInfo{
			{Path: []string{name + ".mkv"}, Length: 1_500_000_000},
		}, 0),
	}
}

func englishMovieResult(adultP float64) v1.Result {
	trace, _ := json.Marshal(map[string]any{
		"audio_language": "english",
		"neural_heads":   map[string]any{"adult_p": adultP},
	})
	return v1.Result{
		Outcome: v1.Completed,
		Proposal: &v1.Proposal{
			ContentType: "movie",
			Language: &v1.LanguageClaim{
				Evidence:     "metadata_claim",
				Audio:        []string{"en"},
				EnglishAudio: "dub",
			},
		},
		Trace: trace,
	}
}

func TestPipelineCurationEnforcementAndHotReload(t *testing.T) {
	store := curation.NewStore(nil, nil, nil)
	committer := &curationStubCommitter{}
	pipe := NewPipeline(PipelineParams{
		Config:              Config{Mode: ModeMappedOnly},
		RequireEnglishAudio: true,
		Curation:            store,
		Processor:           curationStubProcCaller{res: englishMovieResult(0.05)},
		Mapper: curationStubMapper{content: model.Content{
			Type:             model.ContentTypeMovie,
			Source:           model.SourceTmdb,
			ID:               "405774",
			Title:            "Pandora",
			OriginalLanguage: model.ParseLanguage("ko"),
			VoteCount:        model.NewNullUint(520),
		}},
		Committer: committer,
		Metrics:   NewMetrics(),
	})

	// 1. Foreign film without English dub dropped in Stage 2 curation.
	outs := pipe.ProcessBatchImmediate(context.Background(), []IngestItem{
		makeCurationVideoItem("Pandora (2016) [1080p] [BluRay] [YTS.AM]", 101),
	})
	require.Len(t, outs, 1)
	require.False(t, outs[0].Admitted)
	require.Equal(t, "stage2", outs[0].Stage)
	require.Equal(t, "curation_foreign_no_english_dub", outs[0].Detail)
	require.Equal(t, negcache.ReasonNonEnglish, outs[0].Reason)
	require.Empty(t, committer.committed)

	// 2. Same foreign film WITH Western DUBBED tag is admitted with EnglishDub=true.
	outs = pipe.ProcessBatchImmediate(context.Background(), []IngestItem{
		makeCurationVideoItem("Pandora.2016.DUBBED.1080p.WEBRip.x264-GalaxyRG", 102),
	})
	require.Len(t, outs, 1)
	require.True(t, outs[0].Admitted)
	require.Len(t, committer.committed, 1)
	require.True(t, committer.committed[0].EnglishDub)

	// 3. Stage 0 drops foreign dub group (MegaPeer) before calling processor.
	outs = pipe.ProcessBatchImmediate(context.Background(), []IngestItem{
		makeCurationVideoItem("Pandora.2016.Dub.BDRip.1.46Gb.MegaPeer", 103),
	})
	require.False(t, outs[0].Admitted)
	require.Equal(t, "stage0", outs[0].Stage)
	require.Equal(t, "curation_foreign_dub_group", outs[0].Detail)

	// 4. Stage 1 drops adult_p >= max_adult_p (0.55).
	highAdultPipe := NewPipeline(PipelineParams{
		Config:              Config{Mode: ModeMappedOnly},
		RequireEnglishAudio: true,
		Curation:            store,
		Processor:           curationStubProcCaller{res: englishMovieResult(0.56)},
		Mapper: curationStubMapper{content: model.Content{
			Type:             model.ContentTypeMovie,
			Source:           model.SourceTmdb,
			ID:               "777777",
			Title:            "Some Movie",
			OriginalLanguage: model.ParseLanguage("en"),
			VoteCount:        model.NewNullUint(1000),
		}},
		Committer: committer,
		Metrics:   NewMetrics(),
	})
	outs = highAdultPipe.ProcessBatchImmediate(context.Background(), []IngestItem{
		makeCurationVideoItem("Some.Movie.2024.1080p.WEB-DL", 104),
	})
	require.False(t, outs[0].Admitted)
	require.Equal(t, "stage1", outs[0].Stage)
	require.Equal(t, "curation_adult_probability_threshold", outs[0].Detail)

	// 5. Hot-reload policy to add movie:405774 to AllowedTMDBIDs -> now admitted without restarting pipeline.
	p := store.Current().Policy
	p.AllowedTMDBIDs = append(p.AllowedTMDBIDs, "movie:405774")
	_, err := store.SetInMemory(p)
	require.NoError(t, err)

	outs = pipe.ProcessBatchImmediate(context.Background(), []IngestItem{
		makeCurationVideoItem("Pandora (2016) [1080p] [BluRay] [YTS.AM]", 105),
	})
	require.True(t, outs[0].Admitted)
	require.Len(t, committer.committed, 2)
	require.False(t, committer.committed[1].EnglishDub)
}
