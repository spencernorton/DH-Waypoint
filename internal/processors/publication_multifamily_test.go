package processors

import (
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/stretchr/testify/require"
)

func TestPublicationPayloadReasonFailsClosedAcrossFamilies(t *testing.T) {
	two := int64(2)

	// Unrecognized / out-of-scope kinds MUST fail closed.
	for _, kind := range []string{"course", "comic", "archive", "bogus"} {
		require.Equal(t, "unsupported_content_type", publicationPayloadReason(source{
			Name: "Synthetic.Item.pdf", Size: 100, FilesStatus: "single",
		}, kind), kind)
	}

	// Ebook strict validation: EPUB/AZW3/MOBI/PDF only (+ .opf/.jpg sidecars); no archives/comics/executables.
	require.Empty(t, publicationPayloadReason(source{
		Size: 1000, FilesStatus: "multi", FileCount: &two,
		Files: []sourceFile{{Path: "Book.epub", Size: 900}, {Path: "metadata.opf", Size: 100}},
	}, "ebook"))
	for _, badBook := range []string{"Book.zip", "Book.rar", "Book.7z", "Book.cbz", "Book.cbr", "Book.exe", "Book.lnk"} {
		require.NotEmpty(t, publicationPayloadReason(source{
			Name: badBook, Size: 1000, FilesStatus: "single",
		}, "ebook"), badBook)
	}

	// Game default / game_rom profile: console-exclusive formats only, zero host carriers or raw .iso/.bin.
	require.Empty(t, publicationPayloadReason(source{
		Size: 1000, FilesStatus: "multi", FileCount: &two,
		Files: []sourceFile{{Path: "Title.nsp", Size: 950}, {Path: "info.nfo", Size: 50}},
	}, "game"))
	for _, badROM := range []string{"Title.iso", "Title.bin", "Title.exe", "Title.dll", "Title.zip", "Title.lnk"} {
		require.NotEmpty(t, publicationPayloadReason(source{
			Name: badROM, Size: 1000, FilesStatus: "single",
		}, "game"), badROM)
	}

	// Game PC explicit family profile: allows clean installer + data, still blocks hard droppers & unsafe paths/attrs.
	require.Empty(t, publicationPayloadReasonForFamily(source{
		Size: 1000, FilesStatus: "multi", FileCount: &two,
		Files: []sourceFile{{Path: "setup.exe", Size: 200}, {Path: "fg-01.bin", Size: 800}},
	}, "game", FamilyGamePC))
	require.Equal(t, "unsafe_media_payload", publicationPayloadReasonForFamily(source{
		Size: 1000, FilesStatus: "multi", FileCount: &two,
		Files: []sourceFile{{Path: "fg-01.bin", Size: 900}, {Path: "Play.lnk", Size: 100}},
	}, "game", FamilyGamePC))
	require.Equal(t, "unsafe_file_attributes", publicationPayloadReasonForFamily(source{
		Name: "setup.exe", Size: 1000, FilesStatus: "single", Tags: []string{model.UnsafeFileAttributesTag},
	}, "game", FamilyGamePC))
	// P0-4: dominant-video + carrier lure must fail even under FamilyGamePC.
	require.Equal(t, "unsafe_media_payload", publicationPayloadReasonForFamily(source{
		Size: 10000, FilesStatus: "multi", FileCount: &two,
		Files: []sourceFile{{Path: "Movie.2026.mkv", Size: 9000}, {Path: "setup.exe", Size: 1000}},
	}, "game", FamilyGamePC))

	// Software keeps existing installer compatibility while still blocking hard droppers & unsafe paths.
	require.Empty(t, publicationPayloadReason(source{Name: "Fictional.Installer.exe", Size: 100, FilesStatus: "single"}, "software"))
	require.Equal(t, "unsafe_media_payload", publicationPayloadReason(source{Name: "Dropper.vbs", Size: 100, FilesStatus: "single"}, "software"))
	require.Equal(t, "unsafe_media_path", publicationPayloadReason(source{Name: "../evil.exe", Size: 100, FilesStatus: "single"}, "software"))
	require.Equal(t, "unsafe_media_path", publicationPayloadReason(source{
		Size: 100, FilesStatus: "multi", FileCount: &two,
		Files: []sourceFile{{Path: "", Size: 50}, {Path: "app.exe", Size: 50}},
	}, "software"))
}
