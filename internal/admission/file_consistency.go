package admission

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"gorm.io/gorm"
)

// ErrFileEvidenceInconsistent means that a repeat commit was rolled back
// because the release and the stored file evidence contradict each other.
// The same commit keeps failing until the evidence itself is corrected.
var ErrFileEvidenceInconsistent = errors.New("admission: file evidence is inconsistent")

// FileEvidenceReason says which part of the evidence failed.
type FileEvidenceReason string

const (
	// FileEvidenceRelease: the release's own list does not prove itself.
	FileEvidenceRelease FileEvidenceReason = "release_list"
	// FileEvidenceTorrent: the torrents row does not describe the release.
	FileEvidenceTorrent FileEvidenceReason = "torrent_row"
	// FileEvidenceMissing: no file list is stored.
	FileEvidenceMissing FileEvidenceReason = "stored_list_missing"
	// FileEvidenceIncomplete: the stored list lacks files of the release.
	FileEvidenceIncomplete FileEvidenceReason = "stored_list_incomplete"
	// FileEvidenceCorrupt: a stored entry is NULL, negative or ambiguous.
	FileEvidenceCorrupt FileEvidenceReason = "stored_list_corrupt"
	// FileEvidenceMismatch: a stored file is not the release's file.
	FileEvidenceMismatch FileEvidenceReason = "stored_list_mismatch"
)

// FileEvidenceError carries only the reason, so it is safe to log: never a
// name, path, size or hash. It unwraps to ErrFileEvidenceInconsistent.
type FileEvidenceError struct {
	Reason FileEvidenceReason
}

func (e *FileEvidenceError) Error() string {
	return fmt.Sprintf("%s: %s", ErrFileEvidenceInconsistent, e.Reason)
}

func (e *FileEvidenceError) Unwrap() error { return ErrFileEvidenceInconsistent }

// storedTorrent is the part of a torrents row that describes its files.
type storedTorrent struct {
	Size        sql.NullInt64
	FilesCount  sql.NullInt64
	FilesStatus sql.NullString
}

// storedFile is one stored file row. The array columns of a bundle accept
// NULL and negative elements, so nothing about a stored row is assumed.
type storedFile struct {
	Path  sql.NullString
	Size  sql.NullInt64
	Index sql.NullInt64
}

func isPaddingPath(path string) bool {
	return model.IsPaddingFile("", strings.Split(path, "/"))
}

// releaseFiles returns the files of a release by path, or false unless its
// list is the one model.TorrentFromMetadata makes: a multi-file list as long
// as counted, with sizes that add up to the torrent; the first part of a list
// over the threshold; or no list for a single file, which is its own entry.
func releaseFiles(identity protocol.InfoHash, tor model.Torrent) (map[string]model.TorrentFile, bool) {
	if tor.InfoHash != identity || tor.Size == 0 || uint64(tor.Size) > math.MaxInt64 {
		return nil, false
	}
	files := make(map[string]model.TorrentFile, len(tor.Files)+1)
	total := uint64(0)
	for _, f := range tor.Files {
		if _, repeated := files[f.Path]; repeated || f.InfoHash != identity || f.Path == "" ||
			f.Index > math.MaxInt32 || uint64(f.Size) > uint64(tor.Size)-total {
			return nil, false
		}
		total += uint64(f.Size)
		files[f.Path] = f
	}
	count := uint64(tor.FilesCount.Uint)
	switch tor.FilesStatus {
	case model.FilesStatusMulti:
		return files, tor.FilesCount.Valid && len(files) > 0 && uint64(len(files)) == count && total == uint64(tor.Size)
	case model.FilesStatusOverThreshold:
		return files, tor.FilesCount.Valid && len(files) > 0 && uint64(len(files)) < count
	case model.FilesStatusSingle:
		files[tor.Name] = model.TorrentFile{InfoHash: identity, Path: tor.Name, Size: tor.Size}
		return files, len(files) == 1 && (len(tor.Files) == 0 || total == uint64(tor.Size)) && (!tor.FilesCount.Valid || count == 1)
	default:
		return nil, false
	}
}

// checkStoredFiles compares the stored evidence with the release. The rows
// are in the order every reader uses, by index. Nothing is sorted here: both
// index sequences must rise together, which is the original order.
//
// Index numbers may differ by gaps, and padding that the release's list leaves
// out may still be stored: older lists kept it, and readers know it by its
// path. Padding that the release's list keeps is a file like any other.
func checkStoredFiles(identity protocol.InfoHash, tor model.Torrent, row storedTorrent, stored []storedFile) error {
	refuse := func(reason FileEvidenceReason) error { return &FileEvidenceError{Reason: reason} }
	files, ok := releaseFiles(identity, tor)
	if !ok {
		return refuse(FileEvidenceRelease)
	}
	if !row.Size.Valid || row.Size.Int64 < 0 || uint64(row.Size.Int64) != uint64(tor.Size) ||
		row.FilesStatus.String != string(tor.FilesStatus) || row.FilesCount.Valid != tor.FilesCount.Valid ||
		(row.FilesCount.Valid && (row.FilesCount.Int64 < 0 || uint64(row.FilesCount.Int64) != uint64(tor.FilesCount.Uint))) {
		return refuse(FileEvidenceTorrent)
	}
	single := tor.FilesStatus == model.FilesStatusSingle
	if len(stored) == 0 {
		if single {
			return nil
		}
		return refuse(FileEvidenceMissing)
	}
	skipPadding := !single
	for path := range files {
		skipPadding = skipPadding && !isPaddingPath(path)
	}
	matched, lastStored, lastOwn := 0, int64(-1), int64(-1)
	for _, s := range stored {
		if !s.Path.Valid || !s.Size.Valid || s.Size.Int64 < 0 || !s.Index.Valid || s.Index.Int64 <= lastStored {
			return refuse(FileEvidenceCorrupt)
		}
		lastStored = s.Index.Int64
		own, known := files[s.Path.String]
		if !known && skipPadding && isPaddingPath(s.Path.String) {
			continue
		}
		if !known || uint64(own.Size) != uint64(s.Size.Int64) || int64(own.Index) <= lastOwn {
			return refuse(FileEvidenceMismatch)
		}
		lastOwn = int64(own.Index)
		matched++
	}
	if matched != len(files) {
		return refuse(FileEvidenceIncomplete)
	}
	return nil
}

// assertStoredFiles refuses a repeat commit whose release differs from the
// file evidence a later review reads. File lists are written once, so an
// older list would otherwise stay under the refreshed size and count, and the
// review written by this commit would vouch for it. It only reads; the error
// makes the caller's transaction roll back and leaves the evidence as it was.
//
// The caller holds the lock on the torrents row, which lets repeat commits of
// one release through one at a time, and has already read the revision its
// review is bound to. Each query sees what was committed before it, so a list
// changed by another writer is either checked here or has a later revision.
// No lock is taken on the file lists: their writers lock the revision row
// second, and waiting for them here could deadlock.
func assertStoredFiles(newDB func() *gorm.DB, identity protocol.InfoHash, tor model.Torrent) error {
	var rows []storedTorrent
	if err := newDB().Raw(`SELECT size, files_count, files_status FROM torrents WHERE info_hash = ?`, identity).Scan(&rows).Error; err != nil {
		return fmt.Errorf("read stored torrent: %w", err)
	}
	if len(rows) != 1 {
		return &FileEvidenceError{Reason: FileEvidenceTorrent}
	}
	var stored []storedFile
	if err := newDB().Raw(`SELECT path, size, "index" FROM torrent_files_effective WHERE info_hash = ? ORDER BY "index", path`, identity).Scan(&stored).Error; err != nil {
		return fmt.Errorf("read stored files: %w", err)
	}
	return checkStoredFiles(identity, tor, rows[0], stored)
}
