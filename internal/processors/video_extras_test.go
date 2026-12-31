package processors

import (
	"encoding/json"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/stretchr/testify/require"
)

var acceptedVideoExtras = []string{
	"Synthetic.Amber.2031.ac3",
	"Synthetic.Amber.2031.en.sup",
	"Subs/Synthetic Amber (2031).SMI",
	"Synthetic.Amber.2031.1080p.WEB-DL.AAC-GROUP.srr",
	"VIDEO_TS/VIDEO_TS.IFO",
	"VIDEO_TS/VIDEO_TS.BUP",
	"VIDEO_TS/VTS_01_0.IFO",
	"disc 2/VIDEO_TS/vts_12_0.bup",
	"synthetic-amber_files.xml",
	"synthetic-amber.2031_meta.xml",
	"synthetic-amber_reviews.xml",
	"synthetic-amber_meta.sqlite",
}

var refusedVideoExtras = []string{
	// Active, link and archive files.
	"setup.exe", "run.bat", "run.ps1", "run.js", "run.py", "run.sh", "clip.scr",
	"Visit.url", "Visit.website", "Visit.lnk", "Visit.webloc", "Visit.desktop", "Visit.html",
	"Synthetic.Amber.zip", "Synthetic.Amber.7z", "Synthetic.Amber.rar", "Synthetic.Amber.r00",
	"Synthetic.Amber.r01", "Synthetic.Amber.001", "Synthetic.Amber.iso",
	// A second extension hidden in an extra.
	"setup.exe.sup", "setup.exe.en.sup", "setup.exe .sup", "setup.exe-1.srr", "setup.exe_.smi",
	"Visit.url.smi", "Visit.website.sup", "Visit.lnk.srr", "Synthetic.Amber.rar.srr",
	"Synthetic.Amber.r00.srr", "Synthetic.Amber.mkv.ac3", "Synthetic.Amber.srt.smi",
	"Synthetic.Amber.ifo.sup", "setup.exe_meta.xml", "Synthetic.Amber.mp4_files.xml",
	// The extra extension is not the real one.
	"Synthetic.sup.exe", "VIDEO_TS.IFO.exe", "synthetic_meta.xml.js", "Synthetic.srr.lnk",
	// Deceptive or invalid paths.
	"../Synthetic.sup", "/Synthetic.sup", "a//Synthetic.sup", "C:/Synthetic.sup", "a\\Synthetic.sup",
	"setup.exe/Synthetic.sup", "setup.exe /Synthetic.sup", "Synthetic.sup.", "Synthetic.sup ", " Synthetic.sup",
	"Synthetic\u202epus.sup", "Synthetic\u200b.sup", "Synthetic\u200e.sup", "Synthetic\x00.sup", "Synthetic\n.sup",
	"Synthetic\xff.sup", ".sup", "...sup", ".pad/Synthetic.sup", ".PAD/1.srr",
	// Near misses of the DVD and archive.org names.
	"Synthetic.ifo", "Synthetic.bup", "VTS_01_1.IFO", "VTS_00_0.IFO", "VTS_1_0.IFO", "VTS_001_0.IFO",
	"VIDEO_TS.IFO.BUP", "my_VIDEO_TS.IFO", "VIDEO_TS.DAT", "VIDEO_TS",
	"synthetic.xml", "synthetic.sqlite", "_meta.xml", "synthetic_info.xml", "synthetic_files.sqlite",
	"synthetic_meta.xml.xml", "docs/synthetic_meta.xml", "synthetic amber_meta.xml",
	// Other unknown types.
	"Synthetic.bin", "Synthetic.dat", "Synthetic.dts", "Synthetic", "Synthetic.mp3",
}

func videoExtraPack(paths ...string) source {
	src := source{Name: "Synthetic.Amber.2031.1080p", FilesStatus: "multi", Size: 9000, Files: []sourceFile{{Path: "Synthetic.Amber.2031.mkv", Size: 9000}}}
	for i, p := range paths {
		src.Files = append(src.Files, sourceFile{Path: p, Size: 100, Index: i + 1})
		src.Size += 100
	}
	count := int64(len(src.Files))
	src.FileCount = &count
	return src
}

func TestIsVideoExtraFile(t *testing.T) {
	for _, p := range acceptedVideoExtras {
		require.True(t, IsVideoExtraFile(p), "%q", p)
	}
	for _, p := range refusedVideoExtras {
		require.False(t, IsVideoExtraFile(p), "%q", p)
	}
	// The shared lists that other families use stay as they were.
	for _, ext := range []string{"ac3", "sup", "smi", "srr", "ifo", "bup", "xml", "sqlite"} {
		require.False(t, IsAllowedMediaSidecarExt(ext), ext)
		require.False(t, IsBookSidecarExt(ext), ext)
		require.False(t, IsAudioMediaExt(ext), ext)
		require.False(t, IsVideoMediaExt(ext), ext)
	}
}

func TestPublicationAcceptsVideoExtrasOnlyBesideMovieAndTVVideo(t *testing.T) {
	mixed := videoExtraPack(append([]string{"Synthetic.Amber.nfo", "Subs/en.srt"}, acceptedVideoExtras...)...)
	for _, kind := range []string{"movie", "tv_show"} {
		require.Empty(t, publicationPayloadReason(mixed, kind), kind)
	}
	for _, kind := range []string{"xxx", "music", "audiobook", "ebook", "game", "comic", "unknown", ""} {
		require.NotEmpty(t, publicationPayloadReason(mixed, kind), kind)
	}
	for _, extra := range acceptedVideoExtras {
		require.Empty(t, publicationPayloadReason(videoExtraPack(extra), "movie"), extra)
		require.Equal(t, "unsupported_media_sidecar", publicationPayloadReason(videoExtraPack(extra), "xxx"), extra)

		// Every other kind keeps refusing the extra beside its own payload.
		for kind, payload := range map[string]string{"music": "Synthetic.flac", "audiobook": "Synthetic.m4b", "ebook": "Synthetic.epub", "game": "Synthetic.nsp"} {
			src := videoExtraPack(extra)
			src.Files[0].Path = payload
			require.Equal(t, "unsupported_media_sidecar", publicationPayloadReason(src, kind), "%s %s", kind, extra)
			src = videoExtraPack("Synthetic.nfo")
			src.Files[0].Path = payload
			require.Empty(t, publicationPayloadReason(src, kind), kind)
		}

		// An extra is never the media itself.
		require.NotEmpty(t, publicationPayloadReason(source{Name: extra, Size: 100, FilesStatus: "single"}, "movie"), extra)
	}
}

func TestPublicationRefusesUnsafeFilesBesideVideoExtras(t *testing.T) {
	for _, bad := range refusedVideoExtras {
		// The bad file is found wherever it stands in the list.
		require.NotEmpty(t, publicationPayloadReason(videoExtraPack(bad, "a.sup", "VIDEO_TS/VIDEO_TS.IFO"), "movie"), "%q", bad)
		require.NotEmpty(t, publicationPayloadReason(videoExtraPack("a.sup", "VIDEO_TS/VIDEO_TS.IFO", bad), "tv_show"), "%q", bad)
	}
}

func TestPublicationKeepsEvidenceRulesForVideoExtras(t *testing.T) {
	src := videoExtraPack("a.ac3")
	src.Files[0].Size, src.Files[1].Size = 4550, 4550
	require.Equal(t, "missing_media_payload", publicationPayloadReason(src, "movie"), "half video is not mostly video")

	src = videoExtraPack("a.sup")
	src.Size++
	require.Equal(t, "inconsistent_file_evidence", publicationPayloadReason(src, "movie"))

	src = videoExtraPack("a.sup")
	*src.FileCount++
	require.Equal(t, "incomplete_file_evidence", publicationPayloadReason(src, "movie"))

	src = videoExtraPack("a.sup")
	src.Tags = []string{model.UnsafeFileAttributesTag}
	require.Equal(t, "unsafe_file_attributes", publicationPayloadReason(src, "movie"))
}

func TestPublicationAcceptsVideoExtrasForAnimatedFilmAndTV(t *testing.T) {
	for _, tc := range []struct{ name, kind string }{
		{"[SyntheticSubs] Amber Lantern - 07 [1080p]", "tv_show"},
		{"[SyntheticSubs] Amber Lantern The Movie [1080p] [Dual-Audio]", "movie"},
	} {
		src := videoExtraPack(acceptedVideoExtras...)
		src.Name = tc.name
		require.Empty(t, publicationPayloadReason(src, tc.kind), tc.name)
		// The catalogue flag changes nothing: the release is still a movie or a show.
		src.Contents = []json.RawMessage{json.RawMessage(`{"is_anime":true}`)}
		require.Empty(t, publicationPayloadReason(src, tc.kind), tc.name)

		for _, bad := range activeFiles {
			src = videoExtraPack(append([]string{bad}, acceptedVideoExtras...)...)
			src.Name = tc.name
			require.NotEmpty(t, publicationPayloadReason(src, tc.kind), "%s %s", tc.name, bad)
		}
	}
}

var activeFiles = []string{"setup.exe", "run.js", "Visit.url", "Visit.website", "Visit.lnk", "Synthetic.rar", "Synthetic.r00", "setup.exe.sup"}

func TestPublicationRefusesActiveFilesWithVideoExtrasForEveryMediaKind(t *testing.T) {
	for kind, payload := range map[string]string{
		"movie": "Synthetic.mkv", "tv_show": "Synthetic.mkv", "xxx": "Synthetic.mkv",
		"music": "Synthetic.flac", "audiobook": "Synthetic.m4b", "ebook": "Synthetic.epub", "game": "Synthetic.nsp",
	} {
		for _, bad := range activeFiles {
			for _, order := range [][]string{append([]string{bad}, acceptedVideoExtras...), append(append([]string{}, acceptedVideoExtras...), bad)} {
				src := videoExtraPack(order...)
				src.Files[0].Path = payload
				require.NotEmpty(t, publicationPayloadReason(src, kind), "%s %s", kind, bad)
			}
		}
	}
	// The PC game profile still refuses a video pack dressed up with extras.
	require.Equal(t, "unsafe_media_payload", publicationPayloadReasonForFamily(videoExtraPack("a.sup", "setup.exe"), "game", FamilyGamePC))
	require.Equal(t, "unsafe_media_payload", publicationPayloadReasonForFamily(videoExtraPack("a.sup"), "game", FamilyGamePC))
}
