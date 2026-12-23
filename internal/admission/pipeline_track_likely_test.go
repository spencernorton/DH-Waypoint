package admission

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

// foreignReceipt is a completed receipt where the model did not confirm English.
func foreignReceipt(contentType, audio, category string, anime *bool) v1.Result {
	trace := map[string]any{
		"audio_language": audio,
		"neural_heads":   map[string]any{"category": category},
	}
	if anime != nil {
		trace["anime"] = *anime
	}
	raw, _ := json.Marshal(trace)
	return v1.Result{Outcome: v1.Completed, Proposal: &v1.Proposal{ContentType: contentType, Language: &v1.LanguageClaim{Audio: []string{"und"}, Evidence: "metadata_claim"}}, Trace: raw}
}

func boolPtr(b bool) *bool { return &b }

func TestEvaluateStage1DecisionTrackLikely(t *testing.T) {
	cases := []struct {
		name     string
		res      v1.Result
		admit    bool
		wantPass bool
	}{
		{"foreign movie, setting on", foreignReceipt("movie", "foreign", "movie", boolPtr(false)), true, true},
		{"unknown TV, setting on", foreignReceipt("tv_show", "unknown", "tv_show", boolPtr(false)), true, true},
		{"foreign movie, setting off", foreignReceipt("movie", "foreign", "movie", boolPtr(false)), false, false},
		{"anime", foreignReceipt("movie", "foreign", "movie", boolPtr(true)), true, false},
		{"anime flag missing", foreignReceipt("movie", "foreign", "movie", nil), true, false},
		{"model heard no speech", foreignReceipt("movie", "none", "movie", boolPtr(false)), true, false},
		{"audio language missing", foreignReceipt("movie", "", "movie", boolPtr(false)), true, false},
		{"model category is not film or TV", foreignReceipt("movie", "foreign", "music", boolPtr(false)), true, false},
		{"model category missing", foreignReceipt("movie", "foreign", "", boolPtr(false)), true, false},
		{"no trace", v1.Result{Outcome: v1.Completed, Proposal: &v1.Proposal{ContentType: "movie"}}, true, false},
		{"language audio list missing", func() v1.Result {
			r := foreignReceipt("movie", "foreign", "movie", boolPtr(false))
			r.Proposal.Language.Audio = nil
			return r
		}(), true, false},
		{"no language claim", func() v1.Result {
			r := foreignReceipt("movie", "foreign", "movie", boolPtr(false))
			r.Proposal.Language = nil
			return r
		}(), true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ct, confirmed, reason, detail := evaluateStage1Decision(tc.res, true, tc.admit)
			require.False(t, confirmed, "the pass-through never claims English was confirmed")
			if tc.wantPass {
				require.Equal(t, negcache.ReasonNone, reason)
				require.NotEmpty(t, ct)
				return
			}
			require.Equal(t, negcache.ReasonNonEnglish, reason)
			require.Equal(t, "non_english_audio", detail)
		})
	}

	// A confirmed English result and the setting-off default behave as before.
	ct, confirmed, reason, _ := evaluateStage1Decision(englishMovieResult(0.01), true, true)
	require.True(t, confirmed)
	require.Equal(t, negcache.ReasonNone, reason)
	require.Equal(t, model.ContentTypeMovie, ct)
	_, _, reason, _ = evaluateStage1Decision(foreignReceipt("movie", "foreign", "movie", boolPtr(false)), false, true)
	require.Equal(t, negcache.ReasonNone, reason, "English audio not required: no drop, as before")
}

type countingMapper struct {
	content model.Content
	calls   int
}

func (m *countingMapper) Map(_ context.Context, _ MapCandidate) (MappedResult, error) {
	m.calls++
	return MappedResult{Content: m.content, Strategy: "go_local"}, nil
}

func TestPipelineTrackLikelyAdmission(t *testing.T) {
	work := func(lang string) model.Content {
		c := model.Content{Type: model.ContentTypeMovie, Source: model.SourceTmdb, ID: "100", Title: "Synthetic Harbor"}
		if lang != "" {
			c.OriginalLanguage = model.ParseLanguage(lang)
		}
		return c
	}
	run := func(admit bool, res v1.Result, content model.Content, seed uint64) (StageOutcome, *countingMapper, *curationStubCommitter) {
		mapper := &countingMapper{content: content}
		committer := &curationStubCommitter{}
		pipe := NewPipeline(PipelineParams{
			Config:                  Config{Mode: ModeMappedOnly},
			RequireEnglishAudio:     true,
			AdmitEnglishTrackLikely: admit,
			Processor:               curationStubProcCaller{res: res},
			Mapper:                  mapper,
			Committer:               committer,
			Metrics:                 NewMetrics(),
		})
		outs := pipe.ProcessBatchImmediate(context.Background(), []IngestItem{makeCurationVideoItem("Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP", seed)})
		require.Len(t, outs, 1)
		return outs[0], mapper, committer
	}
	foreign := foreignReceipt("movie", "foreign", "movie", boolPtr(false))

	// Setting off: dropped at stage 1 before any catalogue lookup, as today.
	out, mapper, committer := run(false, foreign, work("en"), 201)
	require.False(t, out.Admitted)
	require.Equal(t, "stage1", out.Stage)
	require.Equal(t, "non_english_audio", out.Detail)
	require.Zero(t, mapper.calls)
	require.Empty(t, committer.committed)

	// Setting on, English-original work: passes to the commit, where the SQL rule decides.
	out, mapper, committer = run(true, foreign, work("en"), 202)
	require.True(t, out.Admitted)
	require.Equal(t, 1, mapper.calls)
	require.Len(t, committer.committed, 1)
	require.False(t, committer.committed[0].EnglishDub)

	// Setting on, non-English original or no original language: dropped after the match.
	for i, lang := range []string{"ko", ""} {
		out, mapper, committer = run(true, foreign, work(lang), uint64(203+i))
		require.False(t, out.Admitted, lang)
		require.Equal(t, "stage2", out.Stage)
		require.Equal(t, "track_likely_original_language", out.Detail)
		require.Equal(t, negcache.ReasonNonEnglish, out.Reason)
		require.Equal(t, 1, mapper.calls)
		require.Empty(t, committer.committed)
	}

	// An English-original match of the other content type (the cross-type fallback) is dropped too.
	tvWork := work("en")
	tvWork.Type = model.ContentTypeTvShow
	out, mapper, committer = run(true, foreign, tvWork, 212)
	require.False(t, out.Admitted)
	require.Equal(t, "stage2", out.Stage)
	require.Equal(t, "track_likely_cross_type", out.Detail)
	require.Equal(t, negcache.ReasonNonEnglish, out.Reason)
	require.Empty(t, committer.committed)

	// A result the model confirmed as English is not touched by the new gate.
	out, _, committer = run(true, englishMovieResult(0.01), work("ko"), 210)
	require.True(t, out.Admitted)
	require.Len(t, committer.committed, 1)
}

func TestTrackLikelyOnlyAppliesToVideo(t *testing.T) {
	allowed := []string{"movie", "tv_show", "ebook"}
	res := foreignReceipt("movie", "foreign", "movie", boolPtr(false))
	_, family, confirmed, reason, _ := evaluateStage1DecisionForPolicy(res, allowed, []string{"video"}, true, true)
	require.True(t, isTrackLikelyPass(true, family, confirmed, reason))

	// A book carries no audio claim: it passes stage 1 with confirmed=false but is not track-likely.
	book := v1.Result{Outcome: v1.Completed, Proposal: &v1.Proposal{ContentType: "ebook"}}
	_, family, confirmed, reason, _ = evaluateStage1DecisionForPolicy(book, allowed, []string{"book"}, true, true)
	require.Equal(t, negcache.ReasonNone, reason)
	require.False(t, isTrackLikelyPass(true, family, confirmed, reason))

	// With English audio not required, nothing is track-likely.
	require.False(t, isTrackLikelyPass(false, "video", false, negcache.ReasonNone))
	// A dropped candidate is not a pass.
	require.False(t, isTrackLikelyPass(true, "video", false, negcache.ReasonNonEnglish))
}
