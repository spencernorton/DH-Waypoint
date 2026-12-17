package admission

import (
	"crypto/sha1"
	"errors"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/stretchr/testify/require"
)

func parseRawV1Info(t *testing.T, dict map[string]any) metainfo.ValidatedInfo {
	t.Helper()
	raw, err := bencode.Marshal(dict)
	require.NoError(t, err)
	wireKey := protocol.ID(sha1.Sum(raw))
	validated, err := metainfo.ParseDiscoveredInfo(wireKey, raw)
	require.NoError(t, err)
	return validated
}

func TestEvaluateStage0ParsedV1SingleFileTorrentAllowed(t *testing.T) {
	// Real BEP-9 v1 single-file metadata: UpvertedV1Files() produces 1 synthetic
	// FileInfo with Path == nil. Stage 0 must validate against info.BestName()
	// instead of treating Path == nil as an empty unsafe_media_path.
	validated := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.Show.S01E05.1080p.WEB-DL.x264-GROUP.mkv",
		"length":       int64(16384),
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
	})
	require.Len(t, validated.Files, 1)
	require.Empty(t, validated.Files[0].Path)

	res := EvaluateStage0(validated, nil, nil, nil, []string{"video"})
	require.True(t, res.Allowed, "v1 single-file .mkv must pass Stage 0, got detail=%q", res.Detail)
	require.Equal(t, "mkv", res.PrimaryExt)
	require.Equal(t, int64(16384), res.TotalSize)
	require.Equal(t, 1, res.FilesCount)
}

func TestEvaluateStage0ParsedV1SingleFileSecurityAndCuration(t *testing.T) {
	exeValidated := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.Payload.2026.exe",
		"length":       int64(16384),
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
	})
	exeRes := EvaluateStage0(exeValidated, nil, nil, nil, []string{"video"})
	require.False(t, exeRes.Allowed)
	require.Equal(t, negcache.ReasonUnsafePayload, exeRes.Reason)
	require.Equal(t, "unsafe_media_payload", exeRes.Detail)

	execAttrValidated := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.Movie.2026.mkv",
		"length":       int64(16384),
		"piece length": int64(16384),
		"attr":         "x",
		"pieces":       string(make([]byte, 20)),
	})
	attrRes := EvaluateStage0(execAttrValidated, nil, nil, nil, []string{"video"})
	require.False(t, attrRes.Allowed)
	require.Equal(t, negcache.ReasonUnsafePayload, attrRes.Reason)
	require.Equal(t, "unsafe_file_attributes", attrRes.Detail)

	compiled, err := curation.NormalizeAndCompile(curation.DefaultPolicy())
	require.NoError(t, err)
	adultSingle := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.Hentai.Episode.01.1080p.mkv",
		"length":       int64(16384),
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
	})
	adultRes := EvaluateStage0WithCuration(adultSingle, nil, nil, nil, []string{"video"}, compiled)
	require.False(t, adultRes.Allowed)
	require.Equal(t, negcache.ReasonAdult, adultRes.Reason)
}

func TestEvaluateStage0SkipsBEP47PaddingFilesAndUsesBestPath(t *testing.T) {
	validated := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.Movie.2026.1080p",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 40)),
		"files": []any{
			map[string]any{
				"length":     int64(20000),
				"path":       []any{"Synthetic.Movie.2026.mkv"},
				"path.utf-8": []any{"Synthetic.Movie.2026.mkv"},
			},
			map[string]any{
				"length": int64(12768),
				"attr":   "p",
				"path":   []any{".pad", "12768"},
			},
		},
	})
	res := EvaluateStage0(validated, nil, nil, nil, []string{"video"})
	require.True(t, res.Allowed, "BEP-47 padding files must not trigger unsupported_media_sidecar, got detail=%q", res.Detail)
	require.Equal(t, 1, res.FilesCount)
	require.Equal(t, int64(20000), res.TotalSize)
	require.Equal(t, "mkv", res.PrimaryExt)
}

func TestReleaseAudioRejectedErrorUnwrapsAndClassifies(t *testing.T) {
	conflictErr := &ReleaseAudioRejectedError{Verdict: "conflict"}
	require.True(t, errors.Is(conflictErr, ErrReleaseAudioRejected))
	require.Equal(t, "conflict", classifyStage3AudioVerdict(conflictErr))

	overErr := &ReleaseAudioRejectedError{Verdict: "unknown", OverThreshold: true}
	require.True(t, errors.Is(overErr, ErrReleaseAudioRejected))
	require.Equal(t, "over_threshold", classifyStage3AudioVerdict(overErr))

	packErr := &ReleaseAudioRejectedError{Verdict: "unknown_pack_audio"}
	require.Equal(t, "unknown_pack_audio", classifyStage3AudioVerdict(packErr))

	weirdErr := &ReleaseAudioRejectedError{Verdict: "unexpected_future_state"}
	require.Equal(t, "other", classifyStage3AudioVerdict(weirdErr))
}
