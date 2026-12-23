package admission

import (
	"crypto/sha1"
	"crypto/sha256"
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
	require.Equal(t, 1, res.PaddingFilesCount)
	require.Equal(t, int64(12768), res.PaddingBytes)
	require.Len(t, res.FullFileListSHA256, 64)

	// Genuine BitComet piece-aligned padding also passes and is recorded in Stage 0 summary.
	bitcomet := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.Movie.2026.1080p",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 40)),
		"files": []any{
			map[string]any{
				"length": int64(20000),
				"path":   []any{"Synthetic.Movie.2026.mkv"},
			},
			map[string]any{
				"length": int64(12768),
				"path":   []any{"_____padding_file_0_If you see this file, please update to BitComet 0.85 or above____"},
			},
		},
	})
	bcRes := EvaluateStage0(bitcomet, nil, nil, nil, []string{"video"})
	require.True(t, bcRes.Allowed, "genuine aligned BitComet padding must pass, got detail=%q", bcRes.Detail)
	require.Equal(t, 1, bcRes.PaddingFilesCount)
	require.Equal(t, int64(12768), bcRes.PaddingBytes)
	require.NotEqual(t, res.FullFileListSHA256, bcRes.FullFileListSHA256, "FullFileListSHA256 must bind padding entries")
}

func TestEvaluateStage0BlocksMaliciousAndMalformedPadding(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pieces     int
		files      []any
		wantReason negcache.Reason
		wantDetail string
	}{
		{
			name:   "dotpad_setup_exe_aligned",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(12768), "path": []any{".pad", "setup.exe"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_media_payload",
		},
		{
			name:   "dotpad_setup_exe_with_attr_p",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(12768), "attr": "p", "path": []any{".pad", "setup.exe"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_media_payload",
		},
		{
			name:   "bitcomet_prefix_setup_exe",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(12768), "path": []any{"_____padding_file_0_setup.exe"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_media_payload",
		},
		{
			name:   "attr_p_root_setup_exe",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(12768), "attr": "p", "path": []any{"setup.exe"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_media_payload",
		},
		{
			name:   "attr_p_script_dropper_wsf",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(12768), "attr": "p", "path": []any{".pad", "dropper.wsf"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_media_payload",
		},
		{
			name:   "attr_p_url_lure",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(12768), "attr": "p", "path": []any{".pad", "watch.url"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_media_payload",
		},
		{
			name:   "attr_px_executable_padding",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(12768), "attr": "px", "path": []any{".pad", "12768"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_file_attributes",
		},
		{
			name:   "bidi_override_in_padding_name",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(12768), "attr": "p", "path": []any{".pad", "\u202e12768"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_media_path",
		},
		{
			name:   "unaligned_fake_padding",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(5000), "attr": "p", "path": []any{".pad", "5000"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "invalid_padding_file",
		},
		{
			name:   "oversized_fake_padding_exceeds_piece_length",
			pieces: 3,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(29152), "attr": "p", "path": []any{".pad", "29152"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "invalid_padding_file",
		},
		{
			name:   "leading_padding_at_offset_zero",
			pieces: 3,
			files: []any{
				map[string]any{"length": int64(16384), "attr": "p", "path": []any{".pad", "16384"}},
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "invalid_padding_file",
		},
		{
			name:   "dual_path_spoofed_padding_exe_in_raw_path",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{
					"length":     int64(12768),
					"attr":       "p",
					"path":       []any{"setup.exe"},
					"path.utf-8": []any{".pad", "12768"},
				},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_media_payload",
		},
		{
			name:   "dotpad_sidecar_txt_smuggling",
			pieces: 2,
			files: []any{
				map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
				map[string]any{"length": int64(12768), "path": []any{".pad", "notes.txt"}},
			},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "invalid_padding_file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validated := parseRawV1Info(t, map[string]any{
				"name":         "Synthetic.Movie.2026.1080p",
				"piece length": int64(16384),
				"pieces":       string(make([]byte, tc.pieces*20)),
				"files":        tc.files,
			})
			res := EvaluateStage0(validated, nil, nil, nil, []string{"video"})
			require.False(t, res.Allowed, "case %s must fail Stage 0", tc.name)
			require.Equal(t, tc.wantReason, res.Reason)
			require.Equal(t, tc.wantDetail, res.Detail)
		})
	}
}

func TestEvaluateStage0BlocksSingleFileAttrPAndHybridV1SmuggledPadding(t *testing.T) {
	singlePad := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.Movie.2026.mkv",
		"length":       int64(16384),
		"piece length": int64(16384),
		"attr":         "p",
		"pieces":       string(make([]byte, 20)),
	})
	singleRes := EvaluateStage0(singlePad, nil, nil, nil, []string{"video"})
	require.False(t, singleRes.Allowed)
	require.Equal(t, negcache.ReasonUnsafePayload, singleRes.Reason)
	require.Equal(t, "invalid_padding_file", singleRes.Detail)

	// Hybrid torrent: clean v2 file tree (Movie.mkv + Sub.srt) + v1 padding entry named setup.exe.
	rootMovie := sha256.Sum256([]byte("movie"))
	rootSub := sha256.Sum256([]byte("sub"))
	hybridDict := map[string]any{
		"name":         "Synthetic.Hybrid.Movie.2026",
		"meta version": int64(2),
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 60)), // 3 pieces: 20000+12768=32768 (2) + 1000 (1)
		"files": []any{
			map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
			map[string]any{"length": int64(12768), "attr": "p", "path": []any{".pad", "setup.exe"}},
			map[string]any{"length": int64(1000), "path": []any{"Synthetic.Movie.2026.srt"}},
		},
		"file tree": map[string]any{
			"Synthetic.Movie.2026.mkv": map[string]any{
				"": map[string]any{"length": int64(20000), "pieces root": string(rootMovie[:])},
			},
			"Synthetic.Movie.2026.srt": map[string]any{
				"": map[string]any{"length": int64(1000), "pieces root": string(rootSub[:])},
			},
		},
	}
	raw, err := bencode.Marshal(hybridDict)
	require.NoError(t, err)
	hybridValidated, err := metainfo.ParseInfoBytes(protocol.InfoHashV2(sha256.Sum256(raw)), raw)
	require.NoError(t, err)
	hybridRes := EvaluateStage0(hybridValidated, nil, nil, nil, []string{"video"})
	require.False(t, hybridRes.Allowed, "hybrid v1 padding smuggling setup.exe must fail Stage 0")
	require.Equal(t, negcache.ReasonUnsafePayload, hybridRes.Reason)
	require.Equal(t, "unsafe_media_payload", hybridRes.Detail)

	// Valid hybrid torrent with benign numeric .pad/12768 passes and tracks v1 padding metrics.
	hybridDict["files"] = []any{
		map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
		map[string]any{"length": int64(12768), "attr": "p", "path": []any{".pad", "12768"}},
		map[string]any{"length": int64(1000), "path": []any{"Synthetic.Movie.2026.srt"}},
	}
	rawOK, err := bencode.Marshal(hybridDict)
	require.NoError(t, err)
	hybridOK, err := metainfo.ParseInfoBytes(protocol.InfoHashV2(sha256.Sum256(rawOK)), rawOK)
	require.NoError(t, err)
	hybridOKRes := EvaluateStage0(hybridOK, nil, nil, nil, []string{"video"})
	require.True(t, hybridOKRes.Allowed, "valid hybrid torrent with benign .pad/12768 must pass, got detail=%q", hybridOKRes.Detail)
	require.Equal(t, 1, hybridOKRes.PaddingFilesCount)
	require.Equal(t, int64(12768), hybridOKRes.PaddingBytes)

	// Pure v2 torrent containing a .pad/12768 entry in file tree must NOT be skipped as v1 padding.
	rootPad := sha256.Sum256([]byte("pad"))
	pureV2Raw, err := bencode.Marshal(map[string]any{
		"name":         "Synthetic.PureV2.Movie.2026",
		"meta version": int64(2),
		"piece length": int64(16384),
		"file tree": map[string]any{
			"Synthetic.Movie.2026.mkv": map[string]any{
				"": map[string]any{"length": int64(20000), "pieces root": string(rootMovie[:])},
			},
			".pad": map[string]any{
				"12768": map[string]any{
					"": map[string]any{"length": int64(12768), "pieces root": string(rootPad[:])},
				},
			},
		},
	})
	require.NoError(t, err)
	pureV2, err := metainfo.ParseInfoBytes(protocol.InfoHashV2(sha256.Sum256(pureV2Raw)), pureV2Raw)
	require.NoError(t, err)
	pureV2Res := EvaluateStage0(pureV2, nil, nil, nil, []string{"video"})
	require.False(t, pureV2Res.Allowed, "pure v2 torrent must not skip .pad entries as v1 padding")
	require.Equal(t, negcache.ReasonUnsafePayload, pureV2Res.Reason)
	require.Equal(t, "invalid_padding_file", pureV2Res.Detail)
	require.Empty(t, pureV2Res.FullFileListSHA256, "early failure must not emit a partial FullFileListSHA256")
}

func TestEvaluateStage0HardenedHybridV2DualPathAndPaddingEdgeCases(t *testing.T) {
	rootMovie := sha256.Sum256([]byte("movie-edge"))

	// 1. Single-file hybrid torrent with root info.Attr (x, l, p), symlink, and dual-name spoofing.
	for _, tc := range []struct {
		name       string
		extra      map[string]any
		wantReason negcache.Reason
		wantDetail string
	}{
		{
			name:       "single_hybrid_attr_x",
			extra:      map[string]any{"attr": "x"},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_file_attributes",
		},
		{
			name:       "single_hybrid_attr_uppercase_X",
			extra:      map[string]any{"attr": "X"},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_file_attributes",
		},
		{
			name:       "single_hybrid_attr_l_symlink",
			extra:      map[string]any{"attr": "l", "symlink path": []any{"..", "target"}},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_file_attributes",
		},
		{
			name:       "single_hybrid_attr_p",
			extra:      map[string]any{"attr": "p"},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "invalid_padding_file",
		},
		{
			name:       "single_hybrid_dual_name_setup_exe",
			extra:      map[string]any{"name": "setup.exe", "name.utf-8": "Synthetic.Movie.2026.mkv"},
			wantReason: negcache.ReasonUnsafePayload,
			wantDetail: "unsafe_media_payload",
		},
		{
			name:       "single_hybrid_dual_name_non_blocklisted_command",
			extra:      map[string]any{"name": "exploit.command", "name.utf-8": "Synthetic.Movie.2026.mkv"},
			wantReason: negcache.ReasonNoAllowedMedia,
			wantDetail: "unsupported_media_sidecar",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := map[string]any{
				"name":         "Synthetic.Movie.2026.mkv",
				"length":       int64(16384),
				"meta version": int64(2),
				"piece length": int64(16384),
				"pieces":       string(make([]byte, 20)),
				"file tree": map[string]any{
					"Synthetic.Movie.2026.mkv": map[string]any{
						"": map[string]any{"length": int64(16384), "pieces root": string(rootMovie[:])},
					},
				},
			}
			for k, v := range tc.extra {
				d[k] = v
			}
			raw, err := bencode.Marshal(d)
			require.NoError(t, err)
			validated, err := metainfo.ParseInfoBytes(protocol.InfoHashV2(sha256.Sum256(raw)), raw)
			require.NoError(t, err)
			res := EvaluateStage0(validated, nil, nil, nil, []string{"video"})
			require.False(t, res.Allowed)
			require.Equal(t, tc.wantReason, res.Reason)
			require.Equal(t, tc.wantDetail, res.Detail)
			require.Empty(t, res.FullFileListSHA256)
		})
	}

	// 2. Pure v2 file tree entries carrying attr="x", attr="l"+symlink, and attr="p".
	for _, tc := range []struct {
		name       string
		tree       map[string]any
		wantDetail string
	}{
		{
			name: "v2_tree_attr_x",
			tree: map[string]any{
				"Synthetic.Movie.2026.mkv": map[string]any{
					"": map[string]any{"length": int64(16384), "pieces root": string(rootMovie[:]), "attr": "x"},
				},
			},
			wantDetail: "unsafe_file_attributes",
		},
		{
			name: "v2_tree_attr_l_symlink",
			tree: map[string]any{
				"Synthetic.Movie.2026.mkv": map[string]any{
					"": map[string]any{"length": int64(16384), "pieces root": string(rootMovie[:])},
				},
				"Sub.srt": map[string]any{
					"": map[string]any{"attr": "l", "symlink path": []any{"..", "secret"}},
				},
			},
			wantDetail: "unsafe_file_attributes",
		},
		{
			name: "v2_tree_attr_p",
			tree: map[string]any{
				"Synthetic.Movie.2026.mkv": map[string]any{
					"": map[string]any{"length": int64(16384), "pieces root": string(rootMovie[:])},
				},
				"readme.txt": map[string]any{
					"": map[string]any{"length": int64(0), "attr": "p"},
				},
			},
			wantDetail: "invalid_padding_file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := bencode.Marshal(map[string]any{
				"name":         "Synthetic.V2.Release",
				"meta version": int64(2),
				"piece length": int64(16384),
				"file tree":    tc.tree,
			})
			require.NoError(t, err)
			validated, err := metainfo.ParseInfoBytes(protocol.InfoHashV2(sha256.Sum256(raw)), raw)
			require.NoError(t, err)
			res := EvaluateStage0(validated, nil, nil, nil, []string{"video"})
			require.False(t, res.Allowed)
			require.Equal(t, negcache.ReasonUnsafePayload, res.Reason)
			require.Equal(t, tc.wantDetail, res.Detail)
		})
	}

	// 3. Dual-path & dual-name allowlist enforcement for non-blocklisted extensions (.command, .html, .bin).
	for _, ext := range []string{"command", "html", "bin"} {
		t.Run("v1_single_dual_name_"+ext, func(t *testing.T) {
			v := parseRawV1Info(t, map[string]any{
				"name":         "payload." + ext,
				"name.utf-8":   "Synthetic.Movie.2026.mkv",
				"length":       int64(16384),
				"piece length": int64(16384),
				"pieces":       string(make([]byte, 20)),
			})
			res := EvaluateStage0(v, nil, nil, nil, []string{"video"})
			require.False(t, res.Allowed)
			require.Equal(t, negcache.ReasonNoAllowedMedia, res.Reason)
			require.Equal(t, "unsupported_media_sidecar", res.Detail)
		})
		t.Run("v1_multi_dual_path_"+ext, func(t *testing.T) {
			v := parseRawV1Info(t, map[string]any{
				"name":         "Synthetic.Movie.2026",
				"piece length": int64(16384),
				"pieces":       string(make([]byte, 40)),
				"files": []any{
					map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
					map[string]any{"length": int64(100), "path": []any{"payload." + ext}, "path.utf-8": []any{"readme.txt"}},
				},
			})
			res := EvaluateStage0(v, nil, nil, nil, []string{"video"})
			require.False(t, res.Allowed)
			require.Equal(t, negcache.ReasonNoAllowedMedia, res.Reason)
			require.Equal(t, "unsupported_media_sidecar", res.Detail)
		})
	}

	// 4. Degenerate names, arbitrary attr="p" filenames/bins, .PAD case-variant, nested .pad, BitComet dir smuggling, and attr="p"+symlink.
	for _, tc := range []struct {
		name       string
		entry      map[string]any
		wantDetail string
	}{
		{
			name:       "degenerate_triple_dots",
			entry:      map[string]any{"length": int64(12768), "attr": "p", "path": []any{"..."}},
			wantDetail: "unsafe_media_path",
		},
		{
			name:       "degenerate_spaces",
			entry:      map[string]any{"length": int64(12768), "attr": "p", "path": []any{"   "}},
			wantDetail: "unsafe_media_path",
		},
		{
			name:       "attr_p_arbitrary_bin_name",
			entry:      map[string]any{"length": int64(12768), "attr": "p", "path": []any{"Install_Codec.bin"}},
			wantDetail: "invalid_padding_file",
		},
		{
			name:       "attr_p_arbitrary_extensionless_name",
			entry:      map[string]any{"length": int64(12768), "attr": "p", "path": []any{"Run_Me_First"}},
			wantDetail: "invalid_padding_file",
		},
		{
			name:       "uppercase_dotPAD_with_attr_p",
			entry:      map[string]any{"length": int64(12768), "attr": "p", "path": []any{".PAD", "padding.bin"}},
			wantDetail: "invalid_padding_file",
		},
		{
			name:       "nested_dotpad_subdir",
			entry:      map[string]any{"length": int64(12768), "attr": "p", "path": []any{".pad", "sub", "12768"}},
			wantDetail: "invalid_padding_file",
		},
		{
			name:       "bitcomet_dir_smuggling",
			entry:      map[string]any{"length": int64(12768), "path": []any{"_____padding_file_0_", "setup.exe"}},
			wantDetail: "unsafe_media_payload",
		},
		{
			name:       "attr_p_with_symlink_path",
			entry:      map[string]any{"length": int64(12768), "attr": "p", "path": []any{".pad", "12768"}, "symlink path": []any{"..", "secret"}},
			wantDetail: "unsafe_file_attributes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := parseRawV1Info(t, map[string]any{
				"name":         "Synthetic.Movie.2026",
				"piece length": int64(16384),
				"pieces":       string(make([]byte, 40)),
				"files": []any{
					map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
					tc.entry,
				},
			})
			res := EvaluateStage0(v, nil, nil, nil, []string{"video"})
			require.False(t, res.Allowed)
			require.Equal(t, negcache.ReasonUnsafePayload, res.Reason)
			require.Equal(t, tc.wantDetail, res.Detail)
		})
	}

	// 5. Legitimate zero-byte sidecar before aligned padding and Chinese UTF-8 BitComet padding in a subdir pass deterministically.
	vValid := parseRawV1Info(t, map[string]any{
		"name":         "Synthetic.Movie.2026",
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 40)),
		"files": []any{
			map[string]any{"length": int64(20000), "path": []any{"Synthetic.Movie.2026.mkv"}},
			map[string]any{"length": int64(0), "path": []any{"Subs", "empty.srt"}},
			map[string]any{"length": int64(12768), "path": []any{"Subs", "_____padding_file_0_如果您看到此文件，请升级到BitComet(比特彗星)0.85或以上版本____"}},
		},
	})
	res1 := EvaluateStage0(vValid, nil, nil, nil, []string{"video"})
	res2 := EvaluateStage0(vValid, nil, nil, nil, []string{"video"})
	require.True(t, res1.Allowed, "zero-byte sidecar + aligned Chinese BitComet padding must pass, got detail=%q", res1.Detail)
	require.Equal(t, 1, res1.PaddingFilesCount)
	require.Equal(t, int64(12768), res1.PaddingBytes)
	require.Equal(t, res1.FullFileListSHA256, res2.FullFileListSHA256)
	require.Len(t, res1.FullFileListSHA256, 64)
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
