package tracker

import (
	"math"
	"testing"

	mi "github.com/anacrolix/torrent/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/stretchr/testify/require"
)

func TestUploadPaddingValidationAndAlignment(t *testing.T) {
	hash := protocol.ID{0x01, 0x02}

	t.Run("valid_bep47_padding_stripped", func(t *testing.T) {
		pad := mi.FileInfo{Length: 12768, Path: []string{".pad", "12768"}}
		pad.Attr = "p"
		info := metainfo.Info{
			Name:        "Synthetic.Movie.2026",
			PieceLength: 16384,
			Files: []mi.FileInfo{
				{Length: 20000, Path: []string{"Movie.mkv"}},
				pad,
			},
		}
		require.Equal(t, int64(20000), realInfoSize(info))
		files, err := projectUploadFiles(hash, info)
		require.NoError(t, err)
		require.Len(t, files, 1)
		require.Equal(t, "Movie.mkv", files[0].Path)
	})

	t.Run("spoofed_and_unaligned_padding_retained", func(t *testing.T) {
		spoofed := mi.FileInfo{Length: 12768, Path: []string{"setup.exe"}, PathUtf8: []string{".pad", "12768"}}
		spoofed.Attr = "p"
		unaligned := mi.FileInfo{Length: 5000, Path: []string{".pad", "5000"}}
		unaligned.Attr = "p"
		info := metainfo.Info{
			Name:        "Synthetic.Movie.2026",
			PieceLength: 16384,
			Files: []mi.FileInfo{
				{Length: 20000, Path: []string{"Movie.mkv"}},
				spoofed,
				unaligned,
			},
		}
		require.Equal(t, int64(37768), realInfoSize(info))
		files, err := projectUploadFiles(hash, info)
		require.NoError(t, err)
		require.Len(t, files, 3)
	})

	t.Run("hybrid_only_strips_explicit_attr_p", func(t *testing.T) {
		info := metainfo.Info{
			Name:        "Synthetic.Hybrid",
			MetaVersion: 2,
			PieceLength: 16384,
			Files: []mi.FileInfo{
				{Length: 20000, Path: []string{"Movie.mkv"}},
				// No attr="p": in hybrid torrents, non-attr="p" .pad/ entries are real v2 files.
				{Length: 12768, Path: []string{".pad", "12768"}},
			},
		}
		require.Equal(t, int64(32768), realInfoSize(info))
		files, err := projectUploadFiles(hash, info)
		require.NoError(t, err)
		require.Len(t, files, 2)
	})

	t.Run("negative_and_overflow_lengths_rejected", func(t *testing.T) {
		negInfo := metainfo.Info{
			Name:        "Synthetic.Neg",
			PieceLength: 16384,
			Files: []mi.FileInfo{
				{Length: -500, Path: []string{"Movie.mkv"}},
			},
		}
		require.Equal(t, int64(0), realInfoSize(negInfo))
		_, err := projectUploadFiles(hash, negInfo)
		require.ErrorIs(t, err, ErrInvalidTorrentFile)

		ovfInfo := metainfo.Info{
			Name:        "Synthetic.Overflow",
			PieceLength: 16384,
			Files: []mi.FileInfo{
				{Length: math.MaxInt64 - 10, Path: []string{"A.mkv"}},
				{Length: 100, Path: []string{"B.mkv"}},
			},
		}
		require.Equal(t, int64(math.MaxInt64), realInfoSize(ovfInfo))
		_, err = projectUploadFiles(hash, ovfInfo)
		require.ErrorIs(t, err, ErrInvalidTorrentFile)
	})
}
