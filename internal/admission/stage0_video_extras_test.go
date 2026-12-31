package admission

import (
	"crypto/sha256"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/stretchr/testify/require"
)

var stage0Extras = []string{
	"Synthetic.Amber.2031.ac3", "Synthetic.Amber.2031.en.sup", "Synthetic.Amber.2031.smi",
	"Synthetic.Amber.2031.srr", "VIDEO_TS.IFO", "VTS_01_0.BUP",
	"synthetic-amber_files.xml", "synthetic-amber_meta.xml", "synthetic-amber_meta.sqlite",
}

func extrasFile(path string, size int64) map[string]any {
	return map[string]any{"length": size, "path": []any{path}}
}

func extrasPack(t *testing.T, name string, files ...any) metainfo.ValidatedInfo {
	t.Helper()
	return parseRawV1Info(t, map[string]any{
		"name": name, "piece length": int64(1 << 20), "pieces": string(make([]byte, 20)), "files": files,
	})
}

func TestEvaluateStage0AcceptsVideoExtrasBesideVideo(t *testing.T) {
	files := []any{extrasFile("Synthetic.Amber.2031.mkv", 90000), extrasFile("Synthetic.Amber.nfo", 10)}
	for _, extra := range stage0Extras {
		files = append(files, extrasFile(extra, 100))
		single := EvaluateStage0(extrasPack(t, "Synthetic.Amber.2031", extrasFile("Synthetic.Amber.2031.mkv", 9000), extrasFile(extra, 100)), nil, nil, nil, []string{"video"})
		require.True(t, single.Allowed, "%s: %s", extra, single.Detail)
	}
	all := []string{processors.FamilyVideo, processors.FamilyAudio, processors.FamilyBook, processors.FamilyGameROM, processors.FamilyGamePC}
	res := EvaluateStage0(extrasPack(t, "Synthetic.Amber.2031", files...), nil, nil, nil, all)
	require.True(t, res.Allowed, res.Detail)
	require.Equal(t, []string{processors.FamilyVideo}, res.MatchedFamilies)
	require.Equal(t, len(files), res.FilesCount)
	require.EqualValues(t, len(files), res.FullFileSummary.TotalFiles)
	require.Len(t, res.FullFileListSHA256, 64)

	// The file-list digest still covers names and order.
	files[2], files[3] = files[3], files[2]
	swapped := EvaluateStage0(extrasPack(t, "Synthetic.Amber.2031", files...), nil, nil, nil, all)
	require.True(t, swapped.Allowed, swapped.Detail)
	require.NotEqual(t, res.FullFileListSHA256, swapped.FullFileListSHA256)
}

func TestEvaluateStage0RefusesUnsafeFilesBesideVideoExtras(t *testing.T) {
	for _, bad := range []string{
		"setup.exe", "run.js", "run.py", "Visit.url", "Visit.website", "Visit.lnk",
		"Synthetic.rar", "Synthetic.r00", "Synthetic.zip",
		"setup.exe.sup", "Visit.website.smi", "Synthetic.rar.srr", "Synthetic.mkv.ac3", "Synthetic.sup.exe",
		"setup.exe_meta.xml", "Synthetic.ifo", "VTS_01_1.IFO", "synthetic.xml", "Synthetic.sup.",
		"Synthetic\u202epus.sup", "Synthetic\u200b.sup",
	} {
		video, extra := extrasFile("Synthetic.Amber.2031.mkv", 9000), extrasFile("a.sup", 100)
		for _, files := range [][]any{{extrasFile(bad, 100), video, extra}, {video, extra, extrasFile(bad, 100)}} {
			res := EvaluateStage0(extrasPack(t, "Synthetic.Amber.2031", files...), nil, nil, nil, []string{"video"})
			require.False(t, res.Allowed, "%q", bad)
		}
	}
}

func TestEvaluateStage0KeepsVideoExtrasOutOfOtherReleases(t *testing.T) {
	for _, extra := range stage0Extras {
		for family, payload := range map[string]string{
			processors.FamilyAudio: "Synthetic.flac", processors.FamilyBook: "Synthetic.epub", processors.FamilyGameROM: "Synthetic.nsp",
		} {
			for _, families := range [][]string{{family}, {processors.FamilyVideo, family}} {
				res := EvaluateStage0(extrasPack(t, "Synthetic.Amber", extrasFile(payload, 9000), extrasFile(extra, 100)), nil, nil, nil, families)
				require.False(t, res.Allowed, "%s %s", family, extra)
				require.Equal(t, "unsupported_media_sidecar", res.Detail)
			}
			control := EvaluateStage0(extrasPack(t, "Synthetic.Amber", extrasFile(payload, 9000), extrasFile("a.nfo", 100)), nil, nil, nil, []string{family})
			require.True(t, control.Allowed, "%s: %s", family, control.Detail)
		}

		// Without mostly video by size, or as the only file, an extra is refused.
		half := EvaluateStage0(extrasPack(t, "Synthetic.Amber", extrasFile("Synthetic.mkv", 500), extrasFile(extra, 500)), nil, nil, nil, []string{"video"})
		require.False(t, half.Allowed, extra)
		alone := EvaluateStage0(parseRawV1Info(t, map[string]any{
			"name": extra, "length": int64(500), "piece length": int64(16384), "pieces": string(make([]byte, 20)),
		}), nil, nil, nil, []string{"video"})
		require.False(t, alone.Allowed, extra)
	}
}

func TestEvaluateStage0AcceptsVideoExtrasForAnimatedFilmAndTV(t *testing.T) {
	for _, name := range []string{
		"[SyntheticSubs] Amber Lantern - 07 [1080p]",
		"[SyntheticSubs] Amber Lantern The Movie [1080p] [Dual-Audio]",
	} {
		files := []any{extrasFile("Synthetic.mkv", 90000)}
		for _, extra := range stage0Extras {
			files = append(files, extrasFile(extra, 100))
		}
		res := EvaluateStage0(extrasPack(t, name, files...), nil, nil, nil, []string{"video"})
		require.True(t, res.Allowed, "%s: %s", name, res.Detail)
		require.Equal(t, []string{processors.FamilyVideo}, res.MatchedFamilies)

		res = EvaluateStage0(extrasPack(t, name, append(files, extrasFile("setup.exe", 100))...), nil, nil, nil, []string{"video"})
		require.False(t, res.Allowed, name)
		require.Equal(t, "unsafe_media_payload", res.Detail)
	}
}

func TestEvaluateStage0RefusesActiveFilesWithVideoExtrasInEveryStrictFamily(t *testing.T) {
	for family, payload := range map[string]string{
		processors.FamilyVideo: "Synthetic.mkv", processors.FamilyAudio: "Synthetic.flac",
		processors.FamilyBook: "Synthetic.epub", processors.FamilyGameROM: "Synthetic.nsp",
	} {
		for _, bad := range []string{"setup.exe", "run.js", "Visit.url", "Visit.website", "Visit.lnk", "Synthetic.rar", "Synthetic.r00"} {
			res := EvaluateStage0(extrasPack(t, "Synthetic.Amber", extrasFile(payload, 9000), extrasFile("a.sup", 100), extrasFile("a.srr", 100), extrasFile(bad, 100)), nil, nil, nil, []string{family})
			require.False(t, res.Allowed, "%s %s", family, bad)
		}
	}
	// Enabling PC games does not let a video pack with extras carry a program.
	res := EvaluateStage0(extrasPack(t, "Synthetic.Amber", extrasFile("Synthetic.mkv", 9000), extrasFile("a.sup", 100), extrasFile("setup.exe", 100)), nil, nil, nil, []string{processors.FamilyVideo, processors.FamilyGamePC})
	require.False(t, res.Allowed)
	require.Equal(t, "unsafe_media_payload", res.Detail)
}

func TestEvaluateStage0ChecksBothNamesOfAVideoExtra(t *testing.T) {
	for _, tc := range []struct {
		raw, utf8 string
		want      bool
	}{
		{"extra-1.sup", "extra-2.sup", true},
		{"setup.exe", "extra.sup", false},
		{"extra.sup", "setup.exe", false},
		{"setup.exe.sup", "extra.sup", false},
		{"Visit.website", "extra.sup", false},
		{"extra.srr", "extra.sup", false},
		{"extra.txt", "extra.sup", false},
		{"extra.sup", "extra.txt", false},
		{"extra.sup", "extra.mkv", false},
	} {
		res := EvaluateStage0(extrasPack(t, "Synthetic.Amber.2031", extrasFile("Synthetic.mkv", 9000), map[string]any{
			"length": int64(100), "path": []any{tc.raw}, "path.utf-8": []any{tc.utf8},
		}), nil, nil, nil, []string{"video"})
		require.Equal(t, tc.want, res.Allowed, "%s / %s: %s", tc.raw, tc.utf8, res.Detail)
	}
}

func TestEvaluateStage0ChecksBothLayoutsOfAHybridWithVideoExtras(t *testing.T) {
	leaf := func(size int64) map[string]any {
		root := sha256.Sum256([]byte("synthetic"))
		return map[string]any{"": map[string]any{"length": size, "pieces root": string(root[:])}}
	}
	for _, tc := range []struct {
		name string
		v1   []any
		want bool
	}{
		{"same files", []any{extrasFile("Synthetic.mkv", 16384), extrasFile("a.sup", 100)}, true},
		{"program in v1", []any{extrasFile("Synthetic.mkv", 16384), extrasFile("a.exe", 100)}, false},
		{"hidden program in v1", []any{extrasFile("Synthetic.mkv", 16384), extrasFile("a.exe.sup", 100)}, false},
		{"no video in v1", []any{extrasFile("b.sup", 16384), extrasFile("a.sup", 100)}, false},
	} {
		raw, err := bencode.Marshal(map[string]any{
			"name": "Synthetic.Amber.2031", "meta version": int64(2), "piece length": int64(16384),
			"pieces": string(make([]byte, 40)), "files": tc.v1,
			"file tree": map[string]any{"Synthetic.mkv": leaf(16384), "a.sup": leaf(100)},
		})
		require.NoError(t, err)
		validated, err := metainfo.ParseInfoBytes(protocol.InfoHashV2(sha256.Sum256(raw)), raw)
		if err != nil {
			// The parser refuses layouts that differ before Stage 0 sees them.
			require.False(t, tc.want, "%s: %v", tc.name, err)
			continue
		}
		res := EvaluateStage0(validated, nil, nil, nil, []string{"video"})
		require.Equal(t, tc.want, res.Allowed, "%s: %s", tc.name, res.Detail)
	}
}
