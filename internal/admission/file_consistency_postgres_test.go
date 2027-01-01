package admission

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	mi "github.com/anacrolix/torrent/metainfo"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/migrations"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// consistencyDB is a migrated private schema with one active processor.
type consistencyDB struct {
	gdb       *gorm.DB
	committer *PGCommitter
	target    ProcessorTarget
	job       int
}

func newConsistencyDB(t *testing.T) *consistencyDB {
	t.Helper()
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN to disposable PostgreSQL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	_, err = admin.Exec(ctx, `SELECT pg_advisory_lock(830572);CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;CREATE EXTENSION IF NOT EXISTS btree_gin WITH SCHEMA public;SELECT pg_advisory_unlock(830572)`)
	require.NoError(t, err)
	schema := fmt.Sprintf("admission_consistency_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := admin.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE")
		require.NoError(t, dropErr)
	})
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema + ",public"
	sqlDB := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{Logger: gormlogger.Discard})
	require.NoError(t, err)
	mig, err := migrations.New(migrations.Params{
		DB:     lazy.New(func() (*gorm.DB, error) { return gdb, nil }),
		Logger: zap.NewNop().Sugar(),
	}).Migrator.Get()
	require.NoError(t, err)
	require.NoError(t, mig.Up(ctx))

	require.NoError(t, gdb.Exec(`INSERT INTO metadata_sources(key, name, created_at, updated_at) VALUES ('tmdb', 'TMDB', now(), now()) ON CONFLICT DO NOTHING`).Error)
	require.NoError(t, gdb.Exec(`INSERT INTO torrent_sources(key, name, created_at, updated_at) VALUES ('dht', 'DHT', now(), now()) ON CONFLICT DO NOTHING`).Error)
	d := &consistencyDB{gdb: gdb}
	d.committer = d.newCommitter(true)
	d.target = d.processor(t, "synthetic-consistency", 1)
	return d
}

func (d *consistencyDB) newCommitter(requireEnglishAudio bool) *PGCommitter {
	q := dao.Use(d.gdb)
	return NewPGCommitter(lazy.New(func() (*dao.Query, error) { return q, nil }), dhtms.NewSyncWaker(), requireEnglishAudio, true)
}

// processor registers an active processor.
func (d *consistencyDB) processor(t *testing.T, name string, priority int) ProcessorTarget {
	t.Helper()
	id := v1.Identity{
		ID: name, Version: "1.0.0", ModelVersion: "v1", PolicyVersion: "p1",
		ArtifactDigest: strings.Repeat("b", 64),
		CapabilityDigests: v1.CapabilityDigests{
			SafetyDigest: strings.Repeat("a", 24), PolicyDigest: strings.Repeat("b", 24),
			CoreDigest: strings.Repeat("c", 24), MMGLDigest: strings.Repeat("d", 24),
		},
	}
	manifest, err := json.Marshal(v1.Manifest{Contract: v1.Contract, Processor: id, Capabilities: []v1.Stage{v1.Classify, v1.Extract, v1.Language, v1.Policy}})
	require.NoError(t, err)
	digests, err := json.Marshal(id.CapabilityDigests)
	require.NoError(t, err)
	require.NoError(t, d.gdb.Exec(`INSERT INTO processor_registry(
		id, generation, execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation, revocation_generation,
		capability_digests, driver, endpoint, auth_env, mode, state, priority, configuration, learning, manifest, selector, observed, source
	) VALUES (?, 1, 1, 1, 1, 1, 1, 1, ?::jsonb, 'http', 'http://127.0.0.1:8095', '', 'apply', 'active', ?,
		'{}'::jsonb, '{"enabled":false}'::jsonb, ?::jsonb, '{}'::jsonb, '{}'::jsonb, 'api')`, id.ID, string(digests), priority, string(manifest)).Error)
	return ProcessorTarget{ID: id.ID, Identity: id, ExecutionGeneration: 1, SafetyGeneration: 1, PolicyGeneration: 1, CoreGeneration: 1, MMGLGeneration: 1}
}

func (d *consistencyDB) release(seed uint64, name string, files []mi.FileInfo, length int64) AdmittedRelease {
	d.job++
	job := fmt.Sprintf("%064x", d.job)
	meta := makeValidatedTorrent(seed, name, false, files, length)
	return AdmittedRelease{
		Identity: meta.Identities.Canonical(), Validated: meta, Torrent: model.TorrentFromMetadata(meta, "dht", false, 256),
		Mapped: MappedResult{
			Content: model.Content{Type: model.ContentTypeTvShow, Source: "tmdb", ID: "9001", Title: "Synthetic Harbor"},
			Attributes: classification.ContentAttributes{
				ContentType: model.NewNullContentType(model.ContentTypeTvShow), Episodes: model.Episodes{1: {}},
			},
			Strategy: "go_local",
		},
		Target: d.target, Source: "dht",
		ProcessorResult: v1.Result{
			Binding: v1.Binding{Contract: v1.Contract, JobID: job, InputRevision: job, PipelineRevision: job,
				ConfigurationDigest: job, Processor: d.target.Identity, Stage: v1.Classify},
			Outcome:  v1.Completed,
			Proposal: &v1.Proposal{ContentType: "tv_show", Language: &v1.LanguageClaim{Audio: []string{"en"}, Evidence: "metadata_claim"}},
			Trace:    json.RawMessage(`{"audio_language":"english","anime":false,"neural_heads":{"category":"tv_show"}}`),
		},
	}
}

// evidence is what a later review reads for the release.
type evidence struct {
	Count, Rows     int64
	Size, Sum       int64
	Status          string
	Revision        int64
	ReviewRevision  int64
	Approved        bool
	Pending, Bundle int64
}

func (d *consistencyDB) evidence(t *testing.T, h []byte) (e evidence) {
	t.Helper()
	require.NoError(t, d.gdb.Raw(`SELECT COALESCE(t.files_count,-1),
 (SELECT count(*) FROM torrent_files_for_hash(t.info_hash)),t.size,
 (SELECT COALESCE(sum(size),0) FROM torrent_files_for_hash(t.info_hash))::bigint,t.files_status,
 COALESCE((SELECT revision FROM processor_publication_sources s WHERE s.info_hash=t.info_hash),0),
 COALESCE((SELECT max(source_revision) FROM processor_publication_reviews r WHERE r.info_hash=t.info_hash AND processor_id=?),0),
 COALESCE((SELECT bool_and(approved) FROM processor_publication_reviews r WHERE r.info_hash=t.info_hash AND processor_id=?),false),
 (SELECT count(*) FROM processor_publication_pending p WHERE p.info_hash=t.info_hash),
 (SELECT count(*) FROM torrent_file_bundles b WHERE b.info_hash=t.info_hash)
 FROM torrents t WHERE t.info_hash=?`, d.target.ID, d.target.ID, h).Row().
		Scan(&e.Count, &e.Rows, &e.Size, &e.Sum, &e.Status, &e.Revision, &e.ReviewRevision, &e.Approved, &e.Pending, &e.Bundle))
	return e
}

func season(n int) []mi.FileInfo {
	files := make([]mi.FileInfo, 0, n)
	for i := range n {
		files = append(files, mi.FileInfo{Path: []string{fmt.Sprintf("Synthetic.Harbor.S01E%03d.1080p.WEB-DL.mkv", i+1)}, Length: int64(700_000_000 + i)})
	}
	return files
}

// storedFiles lists index, size and path of the stored files in order.
func (d *consistencyDB) storedFiles(t *testing.T, h []byte) (files []string) {
	t.Helper()
	require.NoError(t, d.gdb.Raw(`SELECT concat_ws(' ',f."index",f.size,f.path) FROM torrents t, torrent_files_for_hash(t.info_hash) f WHERE t.info_hash=? ORDER BY f."index",f.path`, h).Scan(&files).Error)
	return files
}

func (d *consistencyDB) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	require.NoError(t, d.gdb.Exec(sql, args...).Error)
}

// snapshot is every row that a commit can write, of every release and every
// processor, so an equal one means that nothing at all was changed.
func (d *consistencyDB) snapshot(t *testing.T) string {
	t.Helper()
	var all strings.Builder
	for _, table := range []string{
		"torrents", "torrent_files", "torrent_file_bundles", "torrent_contents", "torrents_torrent_sources", "content", "content_attributes",
		"processor_publication_sources", "processor_publication_reviews", "processor_publication_pending",
	} {
		var rows string
		require.NoError(t, d.gdb.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(x) ORDER BY to_jsonb(x)::text),'[]')::text FROM `+table+` x`).Scan(&rows).Error)
		all.WriteString(table + ": " + rows + "\n")
	}
	return all.String()
}

// refuse commits a release whose stored evidence contradicts it, twice as a
// retry would, and requires that the database is left exactly as it was.
func (d *consistencyDB) refuse(t *testing.T, rel AdmittedRelease, want FileEvidenceReason) {
	t.Helper()
	before := d.snapshot(t)
	for range 2 {
		err := d.committer.CommitMapped(context.Background(), rel)
		requireReason(t, want, err)
		require.True(t, before == d.snapshot(t), "a refused commit changed the database")
	}
}

// renew repeats a commit that agrees with the stored evidence: the list and
// its revision stay, and the approval covers them.
func (d *consistencyDB) renew(t *testing.T, rel AdmittedRelease) {
	t.Helper()
	h := rel.Identity.Bytes()
	files, before := d.storedFiles(t, h), d.evidence(t, h)
	for range 2 {
		require.NoError(t, d.committer.CommitMapped(context.Background(), rel))
		got := d.evidence(t, h)
		require.Equal(t, files, d.storedFiles(t, h))
		require.Equal(t, []int64{before.Revision, before.Bundle}, []int64{got.Revision, got.Bundle})
		require.Equal(t, got.Revision, got.ReviewRevision)
		require.True(t, got.Approved)
	}
}

func (d *consistencyDB) tv(seed uint64, files []mi.FileInfo) AdmittedRelease {
	return d.release(seed, fmt.Sprintf("Synthetic.Harbor.S01.%d.1080p.WEB-DL", seed), files, 0)
}

// The reproducer: the same torrent is submitted twice, first with an older and
// shorter list. Both lists agree with their own count and size. Without the
// check the second commit puts 101 files and their size on the torrent,
// keeps the 60 stored ones and approves that at the current revision.
func TestConsistencySequentialListsPostgres(t *testing.T) {
	d := newConsistencyDB(t)
	ctx := context.Background()
	require.NoError(t, d.committer.CommitMapped(ctx, d.tv(50, season(4))), "a neighbour")

	full := d.tv(51, season(101))
	old := shorter(full, 60)
	require.NoError(t, d.committer.CommitMapped(ctx, old))
	got := d.evidence(t, full.Identity.Bytes())
	require.Equal(t, []int64{60, 60}, []int64{got.Count, got.Rows})
	require.True(t, got.Approved)
	d.refuse(t, full, FileEvidenceIncomplete)
	d.renew(t, old)

	// The other way round, the shorter list would put its count on the full one.
	full = d.tv(52, season(101))
	require.NoError(t, d.committer.CommitMapped(ctx, full))
	d.refuse(t, shorter(full, 60), FileEvidenceMismatch)
	d.renew(t, full)
}

func TestConsistencyStaleBundlePostgres(t *testing.T) {
	d := newConsistencyDB(t)
	ctx := context.Background()
	seed := uint64(100)
	for name, tc := range map[string]struct {
		damage string
		want   FileEvidenceReason
	}{
		"missing entries":           {`UPDATE torrent_file_bundles SET indexes=indexes[1:60],paths=paths[1:60],sizes=sizes[1:60],extensions=extensions[1:60] WHERE info_hash=?`, FileEvidenceIncomplete},
		"one size differs":          {`UPDATE torrent_file_bundles SET sizes[7]=5 WHERE info_hash=?`, FileEvidenceMismatch},
		"sizes swapped, same total": {`UPDATE torrent_file_bundles SET sizes[7]=sizes[8],sizes[8]=sizes[7] WHERE info_hash=?`, FileEvidenceMismatch},
		"other original order":      {`UPDATE torrent_file_bundles SET indexes[7]=indexes[8],indexes[8]=indexes[7] WHERE info_hash=?`, FileEvidenceMismatch},
		"other name, same total":    {`UPDATE torrent_file_bundles SET paths[7]='Synthetic.Other.exe' WHERE info_hash=?`, FileEvidenceMismatch},
		"empty":                     {`UPDATE torrent_file_bundles SET indexes='{}',paths='{}',sizes='{}',extensions='{}' WHERE info_hash=?`, FileEvidenceMissing},
		"null size":                 {`UPDATE torrent_file_bundles SET sizes[7]=NULL WHERE info_hash=?`, FileEvidenceCorrupt},
		"null path":                 {`UPDATE torrent_file_bundles SET paths[7]=NULL WHERE info_hash=?`, FileEvidenceCorrupt},
		"negative size":             {`UPDATE torrent_file_bundles SET sizes[7]=-5 WHERE info_hash=?`, FileEvidenceCorrupt},
	} {
		t.Run(name, func(t *testing.T) {
			seed++
			rel := d.tv(seed, season(101))
			require.NoError(t, d.committer.CommitMapped(ctx, rel))
			d.exec(t, tc.damage, rel.Identity)
			d.refuse(t, rel, tc.want)
		})
	}
	t.Run("release that lost part of its list", func(t *testing.T) {
		rel := d.tv(150, season(4))
		require.NoError(t, d.committer.CommitMapped(ctx, rel))
		rel.Torrent.Files = rel.Torrent.Files[:2]
		d.refuse(t, rel, FileEvidenceRelease)
		rel.Torrent.Files = nil
		d.refuse(t, rel, FileEvidenceRelease)
	})
	t.Run("single file with an old list", func(t *testing.T) {
		rel := d.release(151, "Synthetic.Harbor.S01E01.1080p.WEB-DL.mkv", nil, 900_000_000)
		require.NoError(t, d.committer.CommitMapped(ctx, rel))
		d.exec(t, `INSERT INTO torrent_file_bundles(info_hash,indexes,paths,sizes,extensions) SELECT ?,'{0}','{stale.mkv}','{5}','{mkv}'`, rel.Identity)
		d.refuse(t, rel, FileEvidenceMismatch)
	})
	t.Run("list over the threshold", func(t *testing.T) {
		// A partial list may not prove the audio, which is not at issue here.
		strict := d.committer
		defer func() { d.committer = strict }()
		d.committer = d.newCommitter(false)
		rel := d.tv(152, season(6))
		rel.Torrent = model.TorrentFromMetadata(rel.Validated, "dht", false, 4)
		require.Equal(t, model.FilesStatusOverThreshold, rel.Torrent.FilesStatus)
		require.NoError(t, d.committer.CommitMapped(ctx, rel))
		d.renew(t, rel)
		d.exec(t, `UPDATE torrent_file_bundles SET indexes=indexes[1:2],paths=paths[1:2],sizes=sizes[1:2],extensions=extensions[1:2] WHERE info_hash=?`, rel.Identity)
		d.refuse(t, rel, FileEvidenceIncomplete)
	})
}

func TestConsistencyRenewalPostgres(t *testing.T) {
	d := newConsistencyDB(t)
	ctx := context.Background()
	seed := uint64(200)
	for name, files := range map[string][]mi.FileInfo{
		"season":                  season(101),
		"one file in a directory": season(1),
		"repeated path, empty file, names by case only": append(season(2), season(1)[0], file(0, "empty.txt"), file(7, "Info.nfo"), file(5, "info.nfo")),
		"nested, not in path order":                     {file(9, "z", "b", "2.mkv"), file(8, "z", "a", "1.mkv"), file(7, "a.mkv")},
		"non-ASCII":                                     {file(9, "Saison été", "第1話.mkv"), file(8, "Saison e\u0301te\u0301", "第1話.mkv"), file(7, "Сезон 1", "Ø æ.mkv")},
	} {
		t.Run(name, func(t *testing.T) {
			seed++
			rel := d.tv(seed, files)
			require.NoError(t, d.committer.CommitMapped(ctx, rel))
			d.renew(t, rel)
		})
	}
	t.Run("single file without rows", func(t *testing.T) {
		rel := d.release(250, "Synthetic.Harbor.S01E01.1080p.WEB-DL.mkv", nil, 900_000_000)
		require.NoError(t, d.committer.CommitMapped(ctx, rel))
		require.Equal(t, "single", d.evidence(t, rel.Identity.Bytes()).Status)
		d.renew(t, rel)
	})
	t.Run("old padding row", func(t *testing.T) {
		rel := d.tv(251, season(2))
		require.NoError(t, d.committer.CommitMapped(ctx, rel))
		d.exec(t, `UPDATE torrent_file_bundles SET indexes='{0,1,2}',paths=ARRAY[paths[1],'.pad/4096',paths[2]],
 sizes=ARRAY[sizes[1],4096,sizes[2]],extensions=ARRAY['mkv',NULL,'mkv'] WHERE info_hash=?`, rel.Identity)
		d.renew(t, rel)
	})
}

// Another processor meets the same stored list, and neither its refusal nor
// that of the first one touches an approval that either of them holds.
func TestConsistencyOtherProcessorPostgres(t *testing.T) {
	d := newConsistencyDB(t)
	ctx := context.Background()
	full := d.tv(300, season(5))
	old := shorter(full, 3)
	other := d.processor(t, "synthetic-consistency-other", 2)
	otherFull, otherOld := full, old
	for _, rel := range []*AdmittedRelease{&otherFull, &otherOld} {
		rel.Target = other
		rel.ProcessorResult.Processor = other.Identity
	}
	require.NoError(t, d.committer.CommitMapped(ctx, old))
	d.refuse(t, otherFull, FileEvidenceIncomplete)
	require.NoError(t, d.committer.CommitMapped(ctx, otherOld))
	d.refuse(t, full, FileEvidenceIncomplete)
	d.refuse(t, otherFull, FileEvidenceIncomplete)
}

// Movies renew as before, whatever is stored.
func TestConsistencyOtherContentUnchangedPostgres(t *testing.T) {
	d := newConsistencyDB(t)
	ctx := context.Background()
	rel := d.release(350, "Synthetic.Harbor.2019.1080p.WEB-DL", []mi.FileInfo{file(900, "Synthetic.Harbor.2019.mkv"), file(10, "extra.srt")}, 0)
	rel.Mapped.Content.Type = model.ContentTypeMovie
	rel.Mapped.Attributes = classification.ContentAttributes{ContentType: model.NewNullContentType(model.ContentTypeMovie)}
	rel.ProcessorResult.Proposal.ContentType = "movie"
	rel.ProcessorResult.Trace = json.RawMessage(`{"audio_language":"english","anime":false,"neural_heads":{"category":"movie"}}`)
	require.NoError(t, d.committer.CommitMapped(ctx, rel))
	d.exec(t, `UPDATE torrent_file_bundles SET sizes[1]=5 WHERE info_hash=?`, rel.Identity)
	files := d.storedFiles(t, rel.Identity.Bytes())
	require.NoError(t, d.committer.CommitMapped(ctx, rel))
	require.Equal(t, files, d.storedFiles(t, rel.Identity.Bytes()))
}

// A repeat never hides an incomplete legacy list beneath a new bundle.
func TestConsistencyWriteModesPostgres(t *testing.T) {
	d := newConsistencyDB(t)
	ctx := context.Background()
	seed := uint64(400)
	for _, mode := range []string{"legacy", "dual", "compact"} {
		for _, bundled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stale bundle %t", mode, bundled), func(t *testing.T) {
				t.Setenv("STORAGE_FILE_BUNDLES_WRITE", mode)
				seed++
				rel := d.tv(seed, season(3))
				require.NoError(t, d.committer.CommitMapped(ctx, rel))
				d.renew(t, rel)
				d.exec(t, `DELETE FROM torrent_files WHERE info_hash=?`, rel.Identity)
				d.exec(t, `DELETE FROM torrent_file_bundles WHERE info_hash=?`, rel.Identity)
				d.exec(t, `INSERT INTO torrent_files(info_hash,"index",path,size,created_at,updated_at) SELECT ?,0,'stale.mkv',5,now(),now()`, rel.Identity)
				if bundled {
					d.exec(t, `INSERT INTO torrent_file_bundles(info_hash,indexes,paths,sizes,extensions) SELECT ?,'{0}','{stale.mkv}','{5}','{mkv}'`, rel.Identity)
				}
				d.refuse(t, rel, FileEvidenceMismatch)
				var kept int64
				require.NoError(t, d.gdb.Raw(`SELECT count(*) FROM torrent_files WHERE info_hash=? AND path='stale.mkv' AND size=5`, rel.Identity).Scan(&kept).Error)
				require.EqualValues(t, 1, kept)
			})
		}
	}
}

// Another writer changes the list while a repeat commit runs. The commit may
// refuse, or approve the list it saw, but never at the revision of the change.
func TestConsistencyConcurrentChangePostgres(t *testing.T) {
	d := newConsistencyDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rel := d.tv(500, season(5))
	h := rel.Identity.Bytes()
	require.NoError(t, d.committer.CommitMapped(ctx, rel))
	first := d.evidence(t, h)

	change := d.gdb.WithContext(ctx).Begin()
	require.NoError(t, change.Error)
	defer change.Rollback()
	require.NoError(t, change.Exec(`UPDATE torrent_file_bundles SET sizes[1]=5 WHERE info_hash=?`, rel.Identity).Error)
	done := make(chan error, 1)
	go func() { done <- d.committer.CommitMapped(ctx, rel) }()
	var err error
	select {
	case err = <-done:
		require.NoError(t, change.Commit().Error)
	case <-time.After(time.Second):
		require.NoError(t, change.Commit().Error)
		err = <-done
	}
	got := d.evidence(t, h)
	t.Logf("commit: %v; revision %d, was %d, approved at %d", err, got.Revision, first.Revision, got.ReviewRevision)
	require.Greater(t, got.Revision, first.Revision, "the change has its own revision")
	require.Less(t, got.ReviewRevision, got.Revision, "no approval covers the changed list")
	if err != nil {
		require.ErrorIs(t, err, ErrFileEvidenceInconsistent)
	}
	d.refuse(t, rel, FileEvidenceMismatch)
}

// Two lists of one torrent race from the first commit on: one of them is
// stored, and every commit of the other one is refused.
func TestConsistencyConcurrentCommitsPostgres(t *testing.T) {
	d := newConsistencyDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	full := d.tv(600, season(9))
	lists := []AdmittedRelease{full, shorter(full, 4)}
	errs := make([]error, 12)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = d.committer.CommitMapped(ctx, lists[i%2]) })
	}
	wg.Wait()
	got := d.evidence(t, full.Identity.Bytes())
	require.Equal(t, got.Count, got.Rows)
	require.Equal(t, got.Size, got.Sum)
	require.Equal(t, got.Revision, got.ReviewRevision)
	for i, err := range errs {
		if int64(len(lists[i%2].Torrent.Files)) == got.Count {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, ErrFileEvidenceInconsistent)
		}
	}
}

func TestConsistencyAlignedPaddingPostgres(t *testing.T) {
	d := newConsistencyDB(t)
	const piece = 1 << 20
	full := season(2)
	full[0].Length = 701*piece - 4096
	pad := file(4096, ".pad", "4096")
	pad.Attr = "p"
	rel := d.tv(501, []mi.FileInfo{full[0], pad, full[1]})
	rel.Validated.Info.PieceLength = piece
	rel.Torrent = model.TorrentFromMetadata(rel.Validated, "dht", false, 256)
	require.Len(t, rel.Torrent.Files, 2)
	require.EqualValues(t, 2, rel.Torrent.FilesCount.Uint)
	require.EqualValues(t, full[0].Length+full[1].Length, rel.Torrent.Size)
	require.NoError(t, d.committer.CommitMapped(context.Background(), rel))
	d.renew(t, rel)
}

func TestConsistencyLegacyPrefixPostgres(t *testing.T) {
	d := newConsistencyDB(t)
	t.Setenv("STORAGE_FILE_BUNDLES_WRITE", "legacy")
	full := d.tv(502, season(101))
	require.NoError(t, d.committer.CommitMapped(context.Background(), shorter(full, 60)))
	old := d.evidence(t, full.Identity.Bytes())
	require.EqualValues(t, 60, old.Rows)
	d.refuse(t, full, FileEvidenceIncomplete)
}
func TestConsistencyForeignKeysPostgres(t *testing.T) {
	d := newConsistencyDB(t)
	var n int
	require.NoError(t, d.gdb.Raw(`SELECT count(DISTINCT conrelid) FROM pg_constraint WHERE conrelid IN ('torrent_files'::regclass,'torrent_file_bundles'::regclass) AND contype='f' AND confrelid='torrents'::regclass AND confdeltype='c'`).Scan(&n).Error)
	require.Equal(t, 2, n)
}

func TestConsistencyPipelineReconsideration(t *testing.T) {
	item := makeValidatedTorrent(510, "Synthetic.Harbor.S01E02.720p.WEB-DL.mkv", false, nil, 1200000000)
	proc := &stubProcessor{target: ProcessorTarget{Contract: v1.Contract}, fn: func(j v1.Job) (v1.Result, error) {
		return v1.Result{Binding: j.Binding, Outcome: v1.Completed, Proposal: &v1.Proposal{ContentType: "tv_show", Language: &v1.LanguageClaim{Audio: []string{"en"}, Evidence: "metadata_claim"}},
			Trace: json.RawMessage(`{"audio_language":"english","anime":false}`)}, nil
	}}
	committer := &stubCommitter{failErr: &FileEvidenceError{Reason: FileEvidenceIncomplete}}
	pipe := NewPipeline(PipelineParams{Config: Config{Mode: ModeMappedOnly, AllowedMediaFamilies: []string{"video"}, BatchSize: 16},
		RequireEnglishAudio: true, Processor: proc, Mapper: &VideoCatalogMapper{Local: stubLocalSearch{byTitle: map[string]model.Content{
			"synthetic harbor": {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "601", Title: "Synthetic Harbor", ReleaseYear: 1999},
		}}}, Committer: committer, Metrics: NewMetrics()})
	run := func() StageOutcome {
		return pipe.ProcessBatchImmediate(t.Context(), []IngestItem{{Validated: item}})[0]
	}
	r := run()
	require.Equal(t, "file_evidence_inconsistent", r.Detail)
	require.False(t, r.Admitted)
	require.False(t, r.Deferred)
	require.Empty(t, pipe.retries)
	require.Empty(t, committer.committed)
	committer.failErr = fmt.Errorf("temporary database error")
	require.True(t, run().Deferred, "ordinary commit errors still retry")
	committer.failErr = nil
	r = run()
	require.True(t, r.Admitted, r.Detail)
	require.Len(t, committer.committed, 1, "a fresh observation can be considered")
}

// Counts alone cannot distinguish two equal-length lists. The old list has
// 50 padding paths interleaved with 51 real files. All incoming paths are
// programme files. No content from a previous submission may be overwritten.
func TestConsistencyEqualCountsDifferentBytesPostgres(t *testing.T) {
	d := newConsistencyDB(t)
	const deficit = int64(18473163121)
	const npad = 50
	for step, mode := range []string{"legacy", "compact", "dual"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("STORAGE_FILE_BUNDLES_WRITE", mode)
			list := season(101)
			full := d.tv(uint64(800+step), list)
			old := full
			initial := season(101)
			var taken int64
			for j := 0; j < npad; j++ {
				k := 2*j + 1
				// File indexes remain strictly increasing.
				delta := deficit / npad
				if j == npad-1 {
					delta = deficit - taken
				}
				taken += delta
				deltaSize := initial[k].Length - delta
				initial[k] = file(deltaSize, ".pad", fmt.Sprintf("%d-%d", j, deltaSize))
			}
			var prior = makeValidatedTorrent(uint64(800+step), full.Torrent.Name, false, initial, 0)
			old.Torrent = model.TorrentFromMetadata(prior, "dht", false, 256)
			old.Validated = prior
			require.Len(t, old.Torrent.Files, 101)
			require.Equal(t, full.Torrent.FilesCount, old.Torrent.FilesCount)
			require.EqualValues(t, deficit, full.Torrent.Size-old.Torrent.Size)
			require.NoError(t, d.committer.CommitMapped(context.Background(), old))
			d.refuse(t, full, FileEvidenceMismatch)
			d.renew(t, old)
		})
	}
}
