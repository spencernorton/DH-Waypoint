package processors

import (
	"bytes"
	"crypto/sha1"
	"math"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

// Rows stored before padding was left out of file lists count it in
// files_count or not, and leave it out of the size or not. A size that counts
// it says nothing verified it: then only its place in the torrent does.
func TestStoredPaddingIsNotMissingFileEvidence(t *testing.T) {
	const bitComet = "_____padding_file_0_synthetic 0.85 or later____"
	video := sourceFile{Path: "Synthetic.Amber.S01E01.mkv", Size: 16260, Index: 0}
	pad := sourceFile{Path: ".pad/124", Size: 124, Index: 1}
	second := sourceFile{Path: "Synthetic.Amber.S01E02.mkv", Size: 800, Index: 2}
	for _, tc := range []struct {
		label    string
		size     int64
		count    int64
		files    []sourceFile
		want     string
		complete bool
		sent     int
	}{
		{"no padding", 17060, 2, []sourceFile{video, second}, "", true, 2},
		{"no padding, wrong count", 17060, 3, []sourceFile{video, second}, "incomplete_file_evidence", false, 2},
		{"no padding, wrong size", 17061, 2, []sourceFile{video, second}, "inconsistent_file_evidence", true, 2},
		{"count with padding", 17060, 3, []sourceFile{video, pad, second}, "", true, 2},
		{"count without padding", 17060, 2, []sourceFile{video, pad, second}, "", true, 2},
		{"size with padding", 17184, 3, []sourceFile{video, pad, second}, "", true, 2},
		{"BitComet padding", 17060, 2, []sourceFile{video, {Path: bitComet, Size: 124}, second}, "", true, 2},
		{"padding inside the torrent folder", 16260, 2, []sourceFile{video, {Path: "Synthetic.Amber/.pad/7", Size: 7}}, "", true, 1},
		{"padding does not hide a missing file", 17060, 3, []sourceFile{video, pad, pad, second}, "incomplete_file_evidence", false, 2},
		{"only part of the padding explains the size", 17184, 4, []sourceFile{video, pad, pad, second}, "inconsistent_file_evidence", true, 2},
		{"padding that starts at a piece", 34152, 3, []sourceFile{{Path: "Synthetic.Amber.S01E01.mkv", Size: 16384}, {Path: ".pad/16384", Size: 16384, Index: 1}, {Path: "Synthetic.Amber.S01E02.mkv", Size: 1384, Index: 2}}, "", true, 2},
		{"counted padding off the boundary", 17185, 3, []sourceFile{video, {Path: ".pad/125", Size: 125, Index: 1}, second}, "", true, 3},
		{"counted padding after a missing file", 17184, 3, []sourceFile{video, {Path: ".pad/124", Size: 124, Index: 2}, {Path: "Synthetic.Amber.S01E02.mkv", Size: 800, Index: 3}}, "", true, 3},
		{"counted padding before any other file", 17184, 2, []sourceFile{{Path: ".pad/16384", Size: 16384}, {Path: "Synthetic.Amber.S01E01.mkv", Size: 800, Index: 1}}, "", true, 2},
		{"only padding", 124, 1, []sourceFile{pad}, "", true, 1},
		{"negative padding", 17060, 3, []sourceFile{video, {Path: ".pad/1", Size: -1}, second}, "inconsistent_file_evidence", true, 2},
		{"overflowing padding", 17060, 3, []sourceFile{video, {Path: ".pad/1", Size: math.MaxInt64}, second}, "inconsistent_file_evidence", true, 2},
		{"program behind the marker counts", 17060, 2, []sourceFile{video, {Path: ".pad/run.exe", Size: 124}, second}, "incomplete_file_evidence", false, 3},
		{"program behind the marker has a size", 17060, 3, []sourceFile{video, {Path: ".pad/run.exe", Size: 124}, second}, "inconsistent_file_evidence", true, 3},
	} {
		src := source{Name: "Synthetic.Amber.S01", Size: tc.size, FilesStatus: "multi", FileCount: &tc.count, Files: tc.files}
		require.Equal(t, tc.want, fileEvidenceReason(src), tc.label)
		in := src.input(make([]byte, 20), "synthetic-core-v1", false)
		require.Equal(t, tc.complete, in.FilesComplete, tc.label)
		require.Len(t, in.Files, tc.sent, tc.label)
		if tc.complete {
			require.EqualValues(t, tc.sent, *in.FileCount, tc.label)
		} else {
			require.Equal(t, tc.count, *in.FileCount, tc.label)
		}
	}
	// The payload rules skip padding and nothing else.
	three := int64(3)
	src := source{Name: "Synthetic.Amber.S01", Size: 17060, FilesStatus: "multi", FileCount: &three, Files: []sourceFile{video, pad, second}}
	require.Empty(t, publicationPayloadReason(src, "tv_show"))
	src.Size, src.Files = 17184, []sourceFile{video, {Path: ".pad/run.exe", Size: 124}, second}
	require.Equal(t, "unsafe_media_payload", publicationPayloadReason(src, "tv_show"))
	src.Files[1].Path = ".pad/readme.xyz"
	require.Equal(t, "unsupported_media_sidecar", publicationPayloadReason(src, "tv_show"))
	// Neither do they skip a file that only looks like padding.
	src.Files[1] = pad
	require.Empty(t, publicationPayloadReason(src, "tv_show"))
	src.Size, src.Files[1] = 17185, sourceFile{Path: ".pad/125", Size: 125, Index: 1}
	require.Equal(t, "unsupported_media_sidecar", publicationPayloadReason(src, "tv_show"))
	one := int64(1)
	only := source{Name: "Synthetic.Amber.S01", Size: 124, FilesStatus: "multi", FileCount: &one, Files: []sourceFile{pad}}
	require.NotEmpty(t, publicationPayloadReason(only, "tv_show"))
}

// A single-file torrent stores no file rows. A processor gets its file as it
// does for a new find, so that both kinds of torrent look the same to it.
func TestSingleFileTorrentIsSentWithItsFile(t *testing.T) {
	src := source{Name: "Synthetic.Amber.2024.mkv", Size: 734003200, FilesStatus: "single"}
	in := src.input(make([]byte, 20), "synthetic-core-v1", false)
	require.Equal(t, []v1.File{{Path: src.Name, Size: src.Size}}, in.Files)
	require.EqualValues(t, 1, *in.FileCount)
	require.True(t, in.FilesComplete)
	// Nothing is known about the files of these.
	for _, status := range []string{"no_info", "over_threshold", "multi"} {
		src.FilesStatus = status
		in = src.input(make([]byte, 20), "synthetic-core-v1", false)
		require.Empty(t, in.Files, status)
		require.Nil(t, in.FileCount, status)
		require.False(t, in.FilesComplete, status)
	}
}

func TestPayloadEvidenceAcceptsStoredPadding(t *testing.T) {
	_, evidence, _ := fictionalPayloadEvidence(t, "Fictional.Track.wav", fictionalWAV())
	wav := fictionalWAV()
	padding := 16384 - len(wav)
	payload := append(append(bytes.Clone(wav), make([]byte, padding)...), "fictional"...)
	first, last := sha1.Sum(payload[:16384]), sha1.Sum(payload[16384:])
	info, err := bencode.Marshal(map[string]any{"name": "Fictional.Album", "piece length": 16384, "pieces": append(first[:], last[:]...), "files": []any{
		map[string]any{"path": []string{"Fictional.Track.wav"}, "length": len(wav)},
		map[string]any{"path": []string{".pad", "340"}, "length": padding, "attr": "p"},
		map[string]any{"path": []string{"Fictional.Album.nfo"}, "length": 9},
	}})
	require.NoError(t, err)
	h := sha1.Sum(info)
	evidence.Info = info
	evidence.Pieces = []payloadPiece{{Index: 0, Data: payload[:16384]}}
	count := int64(3)
	src := source{Name: "Fictional.Album", Size: int64(len(wav) + 9), FilesStatus: "multi", FileCount: &count, Files: []sourceFile{
		{Path: "Fictional.Track.wav", Size: int64(len(wav)), Index: 0}, {Path: ".pad/340", Size: int64(padding), Index: 1}, {Path: "Fictional.Album.nfo", Size: 9, Index: 2}}}
	_, err = validatePayloadEvidence(h[:], src, "music", evidence)
	require.NoError(t, err)
	src.Size += int64(padding) // some rows count the padding in the size
	_, err = validatePayloadEvidence(h[:], src, "music", evidence)
	require.NoError(t, err)
	src.Size++
	_, err = validatePayloadEvidence(h[:], src, "music", evidence)
	require.ErrorIs(t, err, errPayloadEvidence)
	src.Size -= int64(padding) + 1
	src.Files[2].Index = 3
	_, err = validatePayloadEvidence(h[:], src, "music", evidence)
	require.ErrorIs(t, err, errPayloadEvidence)
}

// An older row with stored padding is reviewed, approved and offered to the
// payload verifier without it.
func TestPostgresStoredPaddingIsReviewed(t *testing.T) {
	s, p, entry := rfSetup(t)
	h := seedTorrent(t, p, 120, "movie")
	_, err := p.Exec(testContext, `UPDATE torrents SET files_status='multi',files_count=2 WHERE info_hash=$1;
 INSERT INTO torrent_files(info_hash,"index",path,size,created_at,updated_at) VALUES
 ($1,0,'Synthetic.Amber.2024.mkv',734003200,now(),now()),($1,1,'.pad/4096',4096,now(),now())`, h)
	require.NoError(t, err)
	require.Equal(t, 1, scanned(t, s))
	require.Zero(t, gated(s))
	lease, err := s.Claim(testContext)
	require.NoError(t, err)
	j, err := s.Prepare(testContext, *lease)
	require.NoError(t, err)
	require.Equal(t, []v1.File{{Path: "Synthetic.Amber.2024.mkv", Size: 734003200}}, j.Input.Files)
	require.True(t, j.Input.FilesComplete)
	require.NoError(t, s.Finish(testContext, *lease, j, policyResult(j), false))
	var approved bool
	require.NoError(t, p.QueryRow(testContext, `SELECT approved FROM processor_publication_reviews WHERE info_hash=$1 AND processor_id=$2`, h, entry.ID).Scan(&approved))
	require.True(t, approved)
	payload, err := s.leasePayload(testContext)
	require.NoError(t, err)
	require.Len(t, payload.Files, 1)
	require.Equal(t, "Synthetic.Amber.2024.mkv", payload.Files[0].Path)
}
