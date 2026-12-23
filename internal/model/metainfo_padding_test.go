package model_test

import (
	"crypto/sha1"
	"crypto/sha256"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	mi "github.com/anacrolix/torrent/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/stretchr/testify/require"
)

func TestSingleFileAttributesSurviveProjection(t *testing.T) {
	piece := sha1.Sum([]byte("synthetic fixture"))
	for _, tc := range []struct {
		attr   string
		unsafe bool
	}{{"", false}, {"x", true}, {"l", true}} {
		raw, err := bencode.Marshal(map[string]any{
			"name": "Fictional.mkv", "length": 17, "piece length": 16384, "pieces": piece[:], "attr": tc.attr,
		})
		require.NoError(t, err)
		info, err := metainfo.ParseInfoBytes(protocol.InfoHashV1(protocol.ID(sha1.Sum(raw))), raw)
		require.NoError(t, err)
		require.Equal(t, tc.unsafe, info.HasUnsafeFileAttributes())
		projected := model.TorrentFromMetadata(info, "fixture", false, 20)
		if tc.unsafe {
			require.Equal(t, model.UnsafeFileAttributesTag, projected.Tags[0].Name)
		} else {
			require.Empty(t, projected.Tags)
		}
	}
}

func TestTorrentFromMetadataRetainsExecutableAttributes(t *testing.T) {
	piece := sha1.Sum([]byte("synthetic fixture"))
	raw, err := bencode.Marshal(map[string]any{
		"name": "Fictional.Show", "piece length": 16384, "pieces": piece[:],
		"files": []map[string]any{
			{"length": 17, "path": []string{"episode.mkv"}, "attr": "x"},
		},
	})
	require.NoError(t, err)
	info, err := metainfo.ParseInfoBytes(protocol.InfoHashV1(protocol.ID(sha1.Sum(raw))), raw)
	require.NoError(t, err)
	projected := model.TorrentFromMetadata(info, "fixture", false, 256)
	require.Len(t, projected.Tags, 1)
	require.Equal(t, model.UnsafeFileAttributesTag, projected.Tags[0].Name)
	require.Equal(t, projected.InfoHash, projected.Tags[0].InfoHash)
}

func TestTorrentFromMetadataSkipsBEP47PaddingAndPreservesOriginalIndexes(t *testing.T) {
	pieces := make([]byte, 40) // 2 pieces of 16384 bytes = 32768 total
	// 2 real files separated by piece-aligned BEP 47 .pad and attr="p" files:
	// 5000 + 11384 = 16384; 6000 + 10384 = 16384.
	rawInfo, err := bencode.Marshal(map[string]any{
		"name":         "Synthetic.Album.FLAC",
		"piece length": 16384,
		"pieces":       pieces,
		"files": []map[string]any{
			{"length": 5000, "path": []string{"01-Track1.flac"}},
			{"length": 11384, "path": []string{".pad", "11384"}},
			{"length": 6000, "path": []string{"02-Track2.flac"}},
			{"length": 10384, "attr": "p", "path": []string{"padding.bin"}},
		},
	})
	require.NoError(t, err)
	ih := sha1.Sum(rawInfo)
	validated, err := metainfo.ParseInfoBytes(protocol.InfoHashV1(protocol.ID(ih)), rawInfo)
	require.NoError(t, err)

	projected := model.TorrentFromMetadata(validated, "dht", false, 2)
	require.Equal(t, model.FilesStatusMulti, projected.FilesStatus, "padding entries must not trip fileLimit=2 when only 2 real files exist")
	require.True(t, projected.FilesCount.Valid)
	require.Equal(t, uint(2), projected.FilesCount.Uint)
	require.Equal(t, uint(11000), projected.Size, "size reflects real non-padding payload bytes")
	require.Len(t, projected.Files, 2)
	require.Equal(t, uint(0), projected.Files[0].Index)
	require.Equal(t, "01-Track1.flac", projected.Files[0].Path)
	require.Equal(t, uint(2), projected.Files[1].Index, "original metainfo file index is preserved across skipped padding")
	require.Equal(t, "02-Track2.flac", projected.Files[1].Path)
}

func TestIsValidPaddingPathAcceptsTheNamesOfCommonCreators(t *testing.T) {
	for creator, path := range map[string][]string{
		"libtorrent": {".pad", "12768"},
		"BiglyBT":    {".pad", "3_12768"},
		"uTorrent":   {".____padding_file", "0"},
	} {
		require.True(t, model.IsValidPaddingPath("p", path), creator)
	}
	require.False(t, model.IsValidPaddingPath("p", []string{".pad", "3_12768.exe"}))
	require.False(t, model.IsValidPaddingPath("p", []string{".pad", "3_12768", "4"}))
}

func TestTorrentFromMetadataRetainsSpoofedOrUnalignedPadding(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pieces   int
		files    []map[string]any
		wantPath string
	}{
		{
			name:   "dotpad_setup_exe_aligned",
			pieces: 2,
			files: []map[string]any{
				{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
				{"length": 12768, "path": []string{".pad", "setup.exe"}},
			},
			wantPath: ".pad/setup.exe",
		},
		{
			name:   "bitcomet_prefix_setup_exe_aligned",
			pieces: 2,
			files: []map[string]any{
				{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
				{"length": 12768, "path": []string{"_____padding_file_0_setup.exe"}},
			},
			wantPath: "_____padding_file_0_setup.exe",
		},
		{
			name:   "attr_p_setup_exe_aligned",
			pieces: 2,
			files: []map[string]any{
				{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
				{"length": 12768, "attr": "p", "path": []string{"setup.exe"}},
			},
			wantPath: "setup.exe",
		},
		{
			name:   "attr_px_exec_padding_aligned",
			pieces: 2,
			files: []map[string]any{
				{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
				{"length": 12768, "attr": "px", "path": []string{".pad", "12768"}},
			},
			wantPath: ".pad/12768",
		},
		{
			name:   "unaligned_dotpad_entry",
			pieces: 2,
			files: []map[string]any{
				{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
				{"length": 5000, "attr": "p", "path": []string{".pad", "5000"}},
			},
			wantPath: ".pad/5000",
		},
		{
			name:   "dual_path_spoofed_padding",
			pieces: 2,
			files: []map[string]any{
				{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
				{"length": 12768, "attr": "p", "path": []string{"setup.exe"}, "path.utf-8": []string{".pad", "12768"}},
			},
			wantPath: ".pad/12768",
		},
		{
			name:   "attr_p_arbitrary_bin",
			pieces: 2,
			files: []map[string]any{
				{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
				{"length": 12768, "attr": "p", "path": []string{"Install_Codec.bin"}},
			},
			wantPath: "Install_Codec.bin",
		},
		{
			name:   "attr_p_arbitrary_extensionless",
			pieces: 2,
			files: []map[string]any{
				{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
				{"length": 12768, "attr": "p", "path": []string{"Run_Me_First"}},
			},
			wantPath: "Run_Me_First",
		},
		{
			name:   "uppercase_dotPAD_with_attr_p",
			pieces: 2,
			files: []map[string]any{
				{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
				{"length": 12768, "attr": "p", "path": []string{".PAD", "padding.bin"}},
			},
			wantPath: ".PAD/padding.bin",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawInfo, err := bencode.Marshal(map[string]any{
				"name":         "Synthetic.Release",
				"piece length": 16384,
				"pieces":       make([]byte, tc.pieces*20),
				"files":        tc.files,
			})
			require.NoError(t, err)
			ih := sha1.Sum(rawInfo)
			validated, err := metainfo.ParseInfoBytes(protocol.InfoHashV1(protocol.ID(ih)), rawInfo)
			require.NoError(t, err)

			projected := model.TorrentFromMetadata(validated, "dht", false, 16)
			require.Len(t, projected.Files, 2, "spoofed or unaligned padding must never be silently stripped")
			require.Equal(t, tc.wantPath, projected.Files[1].Path)
		})
	}
}

func TestTorrentFromMetadataFlagsDualPathExtensionMismatchAndKeepsDuplicateSizeConsistent(t *testing.T) {
	rawInfo, err := bencode.Marshal(map[string]any{
		"name":         "Synthetic.Release",
		"piece length": 16384,
		"pieces":       make([]byte, 40),
		"files": []map[string]any{
			{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
			{"length": 100, "path": []string{"setup.exe"}, "path.utf-8": []string{"readme.txt"}},
		},
	})
	require.NoError(t, err)
	ih := sha1.Sum(rawInfo)
	validated, err := metainfo.ParseInfoBytes(protocol.InfoHashV1(protocol.ID(ih)), rawInfo)
	require.NoError(t, err)

	projected := model.TorrentFromMetadata(validated, "dht", false, 16)
	require.Len(t, projected.Tags, 1)
	require.Equal(t, model.UnsafeFileAttributesTag, projected.Tags[0].Name)

	// Duplicate spoofed attr="p" sharing a real path keeps Size == sum(stored files).
	dupRaw, err := bencode.Marshal(map[string]any{
		"name":         "Synthetic.Dup",
		"piece length": 16384,
		"pieces":       make([]byte, 40),
		"files": []map[string]any{
			{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
			{"length": 12768, "attr": "p", "path": []string{"Synthetic.Movie.2026.mkv"}},
		},
	})
	require.NoError(t, err)
	dupIH := sha1.Sum(dupRaw)
	dupValidated, err := metainfo.ParseInfoBytes(protocol.InfoHashV1(protocol.ID(dupIH)), dupRaw)
	require.NoError(t, err)
	dupProjected := model.TorrentFromMetadata(dupValidated, "dht", false, 16)
	require.Len(t, dupProjected.Files, 1)
	require.Equal(t, uint(20000), dupProjected.Size)

	// Legitimate localized BitComet dual-path padding must NOT receive UnsafeFileAttributesTag.
	bcRaw, err := bencode.Marshal(map[string]any{
		"name":         "Synthetic.BitComet.Release",
		"piece length": 16384,
		"pieces":       make([]byte, 40),
		"files": []map[string]any{
			{"length": 20000, "path": []string{"Synthetic.Movie.2026.mkv"}},
			{
				"length":     12768,
				"path":       []string{"_____padding_file_0_If you see this file, please update to BitComet 0.85 or above____"},
				"path.utf-8": []string{"_____padding_file_0_如果您看到此文件，请升级到BitComet(比特彗星)0.85或以上版本____"},
			},
		},
	})
	require.NoError(t, err)
	bcIH := sha1.Sum(bcRaw)
	bcValidated, err := metainfo.ParseInfoBytes(protocol.InfoHashV1(protocol.ID(bcIH)), bcRaw)
	require.NoError(t, err)
	bcProjected := model.TorrentFromMetadata(bcValidated, "dht", false, 16)
	require.Empty(t, bcProjected.Tags, "legitimate localized BitComet dual-path padding must not be tagged unsafe")
	require.Len(t, bcProjected.Files, 1)

	// Pure v2 multi-file torrent with differing advisory name vs name.utf-8 must NOT receive UnsafeFileAttributesTag.
	rootA := sha256.Sum256([]byte("ep1"))
	v2Raw, err := bencode.Marshal(map[string]any{
		"name":         "Show.S01.1080p",
		"name.utf-8":   "Show.S01.1080p (日本語)",
		"meta version": 2,
		"piece length": 16384,
		"file tree": map[string]any{
			"Show.S01E01.mkv": map[string]any{
				"": map[string]any{"length": 16384, "pieces root": string(rootA[:])},
			},
		},
	})
	require.NoError(t, err)
	v2Validated, err := metainfo.ParseInfoBytes(protocol.InfoHashV2(sha256.Sum256(v2Raw)), v2Raw)
	require.NoError(t, err)
	v2Projected := model.TorrentFromMetadata(v2Validated, "dht", false, 16)
	require.Empty(t, v2Projected.Tags, "pure v2 advisory name.utf-8 must not trigger dual-path extension mismatch tag")
}

// Duplicate paths keep the first occurrence (lowest metainfo index), matching
// the legacy (info_hash, path) first-writer-wins storage key, and FilesCount
// counts only what will actually be stored.
func TestTorrentFromMetadataDeduplicatesDuplicatePaths(t *testing.T) {
	h := protocol.InfoHash{0x42}
	validated := metainfo.ValidatedInfo{
		Info:       mi.Info{Name: "Synthetic.Duplicates"},
		Identities: protocol.TorrentIdentities{V1: &h},
		Files: []mi.FileInfo{
			{Length: 100, Path: []string{"dup.mkv"}},
			{Length: 200, Path: []string{"dup.mkv"}},
			{Length: 300, Path: []string{"other.srt"}},
		},
	}
	projected := model.TorrentFromMetadata(validated, "dht", false, 100)
	require.Equal(t, model.FilesStatusMulti, projected.FilesStatus)
	require.True(t, projected.FilesCount.Valid)
	require.Equal(t, uint(2), projected.FilesCount.Uint)
	require.Len(t, projected.Files, 2)
	require.Equal(t, uint(0), projected.Files[0].Index)
	require.Equal(t, uint(100), projected.Files[0].Size, "first duplicate wins")
	require.Equal(t, "other.srt", projected.Files[1].Path)
	require.Equal(t, uint(2), projected.Files[1].Index)
}
