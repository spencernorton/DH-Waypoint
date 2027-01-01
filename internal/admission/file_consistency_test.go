package admission

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mi "github.com/anacrolix/torrent/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func file(size int64, path ...string) mi.FileInfo { return mi.FileInfo{Path: path, Length: size} }

func storedRow(index int64, path string, size int64) storedFile {
	return storedFile{Path: sql.NullString{String: path, Valid: true}, Size: sql.NullInt64{Int64: size, Valid: true}, Index: sql.NullInt64{Int64: index, Valid: true}}
}

// stored returns what the tables hold right after the release is committed.
func stored(tor model.Torrent) (storedTorrent, []storedFile) {
	row := storedTorrent{
		Size:        sql.NullInt64{Int64: int64(tor.Size), Valid: true},
		FilesCount:  sql.NullInt64{Int64: int64(tor.FilesCount.Uint), Valid: tor.FilesCount.Valid},
		FilesStatus: sql.NullString{String: string(tor.FilesStatus), Valid: true},
	}
	var files []storedFile
	for _, f := range tor.Files {
		files = append(files, storedRow(int64(f.Index), f.Path, int64(f.Size)))
	}
	return row, files
}

func requireReason(t *testing.T, want FileEvidenceReason, err error) {
	t.Helper()
	if want == "" {
		require.NoError(t, err)
		return
	}
	require.ErrorIs(t, err, ErrFileEvidenceInconsistent)
	var evidence *FileEvidenceError
	require.ErrorAs(t, err, &evidence)
	require.Equal(t, want, evidence.Reason)
	require.Equal(t, "admission: file evidence is inconsistent: "+string(want), err.Error(), "nothing but the reason")
}

// Every kind of list that the metadata builder makes agrees with itself.
func TestConsistencyNativeListsAgree(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		files  []mi.FileInfo
		length int64
		status model.FilesStatus
	}{
		"not in path order":  {[]mi.FileInfo{file(20, "b.mkv"), file(10, "a.srt"), file(0, "0.txt")}, 0, model.FilesStatusMulti},
		"one file":           {[]mi.FileInfo{file(20, "b.mkv")}, 0, model.FilesStatusMulti},
		"repeated path":      {[]mi.FileInfo{file(20, "b.mkv"), file(20, "b.mkv"), file(10, "a.srt")}, 0, model.FilesStatusMulti},
		"kept padding":       {[]mi.FileInfo{file(20, "b.mkv"), file(12, ".pad", "12"), file(10, "a.srt")}, 0, model.FilesStatusMulti},
		"nested, non-ASCII":  {[]mi.FileInfo{file(20, "Saison été", "第1話.mkv"), file(10, "Saison e\u0301te\u0301", "第1話.mkv"), file(5, "Сезон 1", "x", "y.srt")}, 0, model.FilesStatusMulti},
		"names by case only": {[]mi.FileInfo{file(7, "Info.nfo"), file(5, "info.nfo")}, 0, model.FilesStatusMulti},
		"over the threshold": {[]mi.FileInfo{file(20, "d"), file(10, "c"), file(5, "b"), file(1, "a")}, 0, model.FilesStatusOverThreshold},
		"single":             {nil, 99, model.FilesStatusSingle},
	} {
		t.Run(name, func(t *testing.T) {
			tor := model.TorrentFromMetadata(makeValidatedTorrent(1, "Synthetic.Harbor.S01", false, tc.files, tc.length), "dht", false, 3)
			require.Equal(t, tc.status, tor.FilesStatus)
			row, files := stored(tor)
			requireReason(t, "", checkStoredFiles(tor.InfoHash, tor, row, files))
			// The release may come back from the database sorted by path.
			slices.Reverse(tor.Files)
			requireReason(t, "", checkStoredFiles(tor.InfoHash, tor, row, files))
		})
	}
}

func TestConsistencyReleaseMustProveItself(t *testing.T) {
	t.Parallel()
	hash := protocol.InfoHash{0x41}
	for name, change := range map[string]func(*model.Torrent){
		"another identity":   func(x *model.Torrent) { x.InfoHash = protocol.InfoHash{0x42} },
		"another's file":     func(x *model.Torrent) { x.Files[1].InfoHash = protocol.InfoHash{0x42} },
		"truncated":          func(x *model.Torrent) { x.Files = x.Files[:1] },
		"no list":            func(x *model.Torrent) { x.Files = nil },
		"no path":            func(x *model.Torrent) { x.Files[1].Path = "" },
		"repeated path":      func(x *model.Torrent) { x.Files[1].Path = x.Files[0].Path },
		"no count":           func(x *model.Torrent) { x.FilesCount = model.NullUint{} },
		"wrong count":        func(x *model.Torrent) { x.FilesCount = model.NewNullUint(3) },
		"larger total":       func(x *model.Torrent) { x.Size++ },
		"smaller total":      func(x *model.Torrent) { x.Size-- },
		"no size":            func(x *model.Torrent) { x.Size, x.Files[0].Size, x.Files[1].Size = 0, 0, 0 },
		"size overflow":      func(x *model.Torrent) { x.Files[0].Size, x.Files[1].Size = math.MaxUint, 1+x.Size },
		"index overflow":     func(x *model.Torrent) { x.Files[1].Index = math.MaxInt32 + 1 },
		"unknown status":     func(x *model.Torrent) { x.FilesStatus = "" },
		"single with two":    func(x *model.Torrent) { x.FilesStatus = model.FilesStatusSingle },
		"complete, but over": func(x *model.Torrent) { x.FilesStatus = model.FilesStatusOverThreshold },
		"over without list": func(x *model.Torrent) {
			x.FilesStatus, x.Files, x.FilesCount = model.FilesStatusOverThreshold, nil, model.NewNullUint(9)
		},
	} {
		t.Run(name, func(t *testing.T) {
			tor := model.Torrent{InfoHash: hash, Size: 30, FilesStatus: model.FilesStatusMulti, FilesCount: model.NewNullUint(2), Files: []model.TorrentFile{
				{InfoHash: hash, Index: 0, Path: "b.mkv", Size: 20}, {InfoHash: hash, Index: 1, Path: "a.srt", Size: 10},
			}}
			row, files := stored(tor)
			requireReason(t, "", checkStoredFiles(hash, tor, row, files))
			change(&tor)
			row, files = stored(tor)
			requireReason(t, FileEvidenceRelease, checkStoredFiles(hash, tor, row, files))
		})
	}
}

func TestConsistencyStoredEvidence(t *testing.T) {
	t.Parallel()
	b, a := storedRow(0, "b.mkv", 20), storedRow(1, "a.srt", 10)
	at := func(f storedFile, index int64) storedFile { f.Index.Int64 = index; return f }
	null := func(change func(*storedFile)) []storedFile { f := a; change(&f); return []storedFile{b, f} }
	multi := model.TorrentFromMetadata(makeValidatedTorrent(1, "Synthetic.Harbor.S01", false, []mi.FileInfo{file(20, "b.mkv"), file(10, "a.srt")}, 0), "dht", false, 2)
	over := model.TorrentFromMetadata(makeValidatedTorrent(2, "Synthetic.Harbor.S01", false, []mi.FileInfo{file(20, "b.mkv"), file(10, "a.srt"), file(5, "c.srt")}, 0), "dht", false, 2)
	padded := model.TorrentFromMetadata(makeValidatedTorrent(3, "Synthetic.Harbor.S01", false, []mi.FileInfo{file(20, "b.mkv"), file(5, ".pad", "5"), file(10, "a.srt")}, 0), "dht", false, 3)
	single := model.TorrentFromMetadata(makeValidatedTorrent(4, "Synthetic.Harbor.S01E01.mkv", false, nil, 99), "dht", false, 2)
	for name, tc := range map[string]struct {
		tor    model.Torrent
		stored []storedFile
		want   FileEvidenceReason
	}{
		"gap in the index":          {multi, []storedFile{b, at(a, 2)}, ""},
		"old padding row":           {multi, []storedFile{b, storedRow(1, ".pad/12", 12), at(a, 2)}, ""},
		"missing":                   {multi, nil, FileEvidenceMissing},
		"truncated":                 {multi, []storedFile{b}, FileEvidenceIncomplete},
		"only padding":              {multi, []storedFile{storedRow(0, ".pad/12", 12)}, FileEvidenceIncomplete},
		"other original order":      {multi, []storedFile{at(a, 0), at(b, 1)}, FileEvidenceMismatch},
		"extra file":                {multi, []storedFile{b, a, storedRow(2, "c.exe", 0)}, FileEvidenceMismatch},
		"sizes swapped, same total": {multi, []storedFile{storedRow(0, "b.mkv", 10), storedRow(1, "a.srt", 20)}, FileEvidenceMismatch},
		"renamed file":              {multi, []storedFile{b, storedRow(1, "a.exe", 10)}, FileEvidenceMismatch},
		"other case":                {multi, []storedFile{b, storedRow(1, "A.srt", 10)}, FileEvidenceMismatch},
		"repeated file":             {multi, []storedFile{b, at(b, 1), at(a, 2)}, FileEvidenceMismatch},
		"shared index":              {multi, []storedFile{b, at(a, 0)}, FileEvidenceCorrupt},
		"negative index":            {multi, []storedFile{at(b, -1), a}, FileEvidenceCorrupt},
		"negative size":             {multi, []storedFile{b, storedRow(1, "a.srt", -10)}, FileEvidenceCorrupt},
		"negative padding":          {multi, []storedFile{b, storedRow(1, ".pad/12", -12), at(a, 2)}, FileEvidenceCorrupt},
		"null path":                 {multi, null(func(f *storedFile) { f.Path = sql.NullString{} }), FileEvidenceCorrupt},
		"null size":                 {multi, null(func(f *storedFile) { f.Size = sql.NullInt64{} }), FileEvidenceCorrupt},
		"null index":                {multi, null(func(f *storedFile) { f.Index = sql.NullInt64{} }), FileEvidenceCorrupt},
		"kept padding missing":      {padded, []storedFile{b, at(a, 2)}, FileEvidenceIncomplete},
		"kept and other padding":    {padded, []storedFile{b, storedRow(1, ".pad/5", 5), at(a, 2), storedRow(3, ".pad/6", 6)}, FileEvidenceMismatch},
		"over: missing":             {over, nil, FileEvidenceMissing},
		"over: shorter":             {over, []storedFile{b}, FileEvidenceIncomplete},
		"over: longer":              {over, []storedFile{b, a, storedRow(2, "c.srt", 5)}, FileEvidenceMismatch},
		"over: other file":          {over, []storedFile{b, storedRow(1, "x.srt", 10)}, FileEvidenceMismatch},
		"single: its own row":       {single, []storedFile{storedRow(0, "Synthetic.Harbor.S01E01.mkv", 99)}, ""},
		"single: old list":          {single, []storedFile{b, a}, FileEvidenceMismatch},
		"single: other size":        {single, []storedFile{storedRow(0, "Synthetic.Harbor.S01E01.mkv", 98)}, FileEvidenceMismatch},
		"single: padding":           {single, []storedFile{storedRow(0, ".pad/12", 12)}, FileEvidenceMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			row, _ := stored(tc.tor)
			requireReason(t, tc.want, checkStoredFiles(tc.tor.InfoHash, tc.tor, row, tc.stored))
		})
	}
	for name, change := range map[string]func(*storedTorrent){
		"size":       func(r *storedTorrent) { r.Size.Int64++ },
		"null size":  func(r *storedTorrent) { r.Size = sql.NullInt64{} },
		"count":      func(r *storedTorrent) { r.FilesCount.Int64-- },
		"null count": func(r *storedTorrent) { r.FilesCount = sql.NullInt64{} },
		"status":     func(r *storedTorrent) { r.FilesStatus.String = "over_threshold" },
	} {
		t.Run("torrents row, "+name, func(t *testing.T) {
			row, files := stored(multi)
			change(&row)
			requireReason(t, FileEvidenceTorrent, checkStoredFiles(multi.InfoHash, multi, row, files))
		})
	}
}

// shorter is the release as an older, shorter submission described it: the
// same torrent, with a list, count and size that agree with each other.
func shorter(rel AdmittedRelease, n int) AdmittedRelease {
	rel.Torrent.Files = slices.Clone(rel.Torrent.Files[:n])
	rel.Torrent.FilesCount = model.NewNullUint(uint(n))
	rel.Torrent.Size = 0
	for _, f := range rel.Torrent.Files {
		rel.Torrent.Size += f.Size
	}
	return rel
}

type anyValue struct{}

func (anyValue) ConvertValue(v any) (driver.Value, error) { return fmt.Sprint(v), nil }

// The real commit, statement by statement: the check follows the write of the
// file list and the revision, comes before the approval, and ends the whole
// transaction. Any statement not listed here fails the test, so nothing
// touches the stored list.
func TestConsistencyCommitTransaction(t *testing.T) {
	t.Setenv("STORAGE_FILE_BUNDLES_WRITE", "compact")
	errStop := errors.New("reached the approval")
	for name, tc := range map[string]struct {
		movie, created, short bool
		want                  error
	}{
		"repeat TV commit, same list":      {want: errStop},
		"repeat TV commit, old short list": {short: true, want: ErrFileEvidenceInconsistent},
		"first TV commit is not checked":   {created: true, want: errStop},
		"repeat movie commit is as it was": {movie: true, short: true, want: errStop},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.ValueConverterOption(anyValue{}))
			require.NoError(t, err)
			defer db.Close()
			gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{Logger: gormlogger.Discard, DisableAutomaticPing: true})
			require.NoError(t, err)
			q := dao.Use(gdb)
			committer := NewPGCommitter(lazy.New(func() (*dao.Query, error) { return q, nil }), nil, true, true)

			rel := (&consistencyDB{}).release(1, "Synthetic.Harbor.S01.1080p.WEB-DL", season(5), 0)
			rel.Mapped.Content.CreatedAt = time.Now()
			if tc.movie {
				rel.Mapped.Content.Type = model.ContentTypeMovie
			}
			older := rel
			if tc.short {
				older = shorter(rel, 3)
			}
			inserted := int64(0)
			if tc.created {
				inserted = 1
			}
			mock.ExpectBegin()
			mock.ExpectExec(`^INSERT INTO "torrents" .* ON CONFLICT \("info_hash"\) DO NOTHING$`).WillReturnResult(sqlmock.NewResult(0, inserted))
			if !tc.created {
				mock.ExpectExec(`^UPDATE "torrents" SET`).WillReturnResult(sqlmock.NewResult(0, 1))
			}
			if tc.created || tc.movie {
				mock.ExpectExec(`^INSERT INTO torrent_file_bundles.* ON CONFLICT\(info_hash\) DO NOTHING$`).WillReturnResult(sqlmock.NewResult(0, inserted))
			}
			mock.ExpectExec(`^DELETE FROM torrent_contents WHERE`).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(`^INSERT INTO "torrent_contents"`).WillReturnRows(sqlmock.NewRows([]string{"published_at"}).AddRow(time.Now()))
			mock.ExpectExec(`^INSERT INTO "torrents_torrent_sources"`).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery(`processor_publication_sources`).WillReturnRows(sqlmock.NewRows([]string{"revision"}).AddRow(7))
			if !tc.created && !tc.movie {
				row, _ := stored(rel.Torrent)
				mock.ExpectQuery(`^SELECT size, files_count, files_status FROM torrents WHERE info_hash = \$1$`).
					WillReturnRows(sqlmock.NewRows([]string{"size", "files_count", "files_status"}).AddRow(row.Size.Int64, row.FilesCount.Int64, row.FilesStatus.String))
				_, files := stored(older.Torrent)
				rows := sqlmock.NewRows([]string{"path", "size", "index"})
				for _, f := range files {
					rows.AddRow(f.Path.String, f.Size.Int64, f.Index.Int64)
				}
				mock.ExpectQuery(regexp.QuoteMeta(`SELECT path, size, "index" FROM torrent_files_effective WHERE info_hash = $1 ORDER BY "index", path`)).WillReturnRows(rows)
			}
			if errors.Is(tc.want, errStop) {
				mock.ExpectExec(`set_config`).WillReturnError(errStop)
			}
			mock.ExpectRollback()

			err = committer.CommitMapped(context.Background(), rel)
			require.NoError(t, mock.ExpectationsWereMet(), "commit returned: %v", err)
			require.ErrorIs(t, err, tc.want)
			if tc.short && !tc.movie {
				requireReason(t, FileEvidenceIncomplete, err)
				require.False(t, strings.Contains(err.Error(), "Harbor"))
			}
		})
	}
}

func TestConsistencyPipelineDisposition(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		deferIt bool
	}{
		{"conflict", &FileEvidenceError{Reason: FileEvidenceMismatch}, false},
		{"storage outage", errors.New("storage offline"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nc, err := negcache.Open(negcache.Config{Enabled: true, MaxEntries: 16384}, nil)
			require.NoError(t, err)
			defer nc.Close()
			item := makeValidatedTorrent(4101, "Synthetic.Harbor.S01E01.1080p.mkv", false, nil, 900000000)
			a := englishMovieResult(0.01)
			a.Proposal.ContentType = "tv_show"
			q := &stubSeedQueuer{}
			pipe := NewPipeline(PipelineParams{
				Config:    Config{Mode: ModeMappedOnly, AllowedMediaFamilies: []string{"video"}, MaxRetries: 1},
				Processor: curationStubProcCaller{res: a}, Mapper: curationStubMapper{content: model.Content{Type: model.ContentTypeTvShow, Source: "tmdb", ID: "9001", Title: "Synthetic Harbor"}},
				Committer: &stubCommitter{failErr: tc.err}, SeedQueuer: q, NegCache: nc, Metrics: NewMetrics(),
			})
			outcomes := pipe.ProcessBatchImmediate(t.Context(), []IngestItem{{Validated: item}})
			require.Len(t, outcomes, 1)
			require.Equal(t, "stage3", outcomes[0].Stage)
			require.Equal(t, tc.deferIt, outcomes[0].Deferred)
			if !tc.deferIt {
				require.Equal(t, "file_evidence_inconsistent", outcomes[0].Detail)
				require.Empty(t, pipe.retries)
			} else {
				require.Len(t, pipe.retries, 1)
			}
			_, hit := nc.Contains(item.Identities.Canonical(), time.Now())
			require.False(t, hit)
			require.Empty(t, q.queued)
		})
	}
}
