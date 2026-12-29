package migrationssql

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

// Migration 00117 judges an English original the model called anime like any
// other release, corrects the stored reviews, and rolls back to the old rule.
func TestEnglishOriginalNotAnimeUpDown(t *testing.T) {
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN to a disposable PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	_, err = admin.ExecContext(ctx, `SELECT pg_advisory_lock(830571);CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;CREATE EXTENSION IF NOT EXISTS btree_gin WITH SCHEMA public;SELECT pg_advisory_unlock(830571)`)
	require.NoError(t, err)
	schema := fmt.Sprintf("dh_waypoint_not_anime_mig_test_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err = admin.ExecContext(ctx, "CREATE SCHEMA "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_, cleanupErr := admin.ExecContext(cleanup, "DROP SCHEMA "+quoted+" CASCADE")
		require.NoError(t, cleanupErr)
	})
	cfg.RuntimeParams["search_path"] = schema + ",public"
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	provider, err := goose.NewProvider(goose.DialectPostgres, db, FS)
	require.NoError(t, err)
	_, err = provider.UpTo(ctx, 116)
	require.NoError(t, err)

	const episode, pack = "Synthetic.Harbor.S01E02.1080p.WEB-DL.x264-GRP.mkv", "Synthetic.Harbor.S01.1080p.WEB-DL.x264-GRP"
	packFiles := []string{"Synthetic.Harbor.S01E01.mkv", "Synthetic.Harbor.S01E02.mkv"}
	cases := []struct {
		label, name string
		files       []string
		languages   []string // original language per work, "" is NULL
		noReceipt   bool     // the receipt is pruned after the review
		before      string
		after       string // what a new review gets; a stored one too, unless noReceipt
	}{
		{"English original, one episode", episode, nil, []string{"en"}, false, "unknown_dub", "english_main"},
		{"English original, season pack", pack, packFiles, []string{"en"}, false, "unknown_pack_audio", "english_main"},
		{"two English works", episode, nil, []string{"en", "en"}, false, "unknown_dub", "english_main"},
		{"Japanese original", episode, nil, []string{"ja"}, false, "unknown_dub", "unknown_dub"},
		{"Japanese original, season pack", pack, packFiles, []string{"ja"}, false, "unknown_pack_audio", "unknown_pack_audio"},
		{"no original language", episode, nil, []string{""}, false, "unknown_dub", "unknown_dub"},
		{"no matched work", episode, nil, nil, false, "unknown_dub", "unknown_dub"},
		{"one English, one Japanese work", episode, nil, []string{"en", "ja"}, false, "unknown_dub", "unknown_dub"},
		{"one English work, one without a language", episode, nil, []string{"en", ""}, false, "unknown_dub", "unknown_dub"},
		{"MULTi name", "Synthetic.Harbor.S01E02.MULTi.1080p.WEB-DL.x264-GRP.mkv", nil, []string{"en"}, false, "unknown", "unknown"},
		{"foreign-audio name", "Synthetic.Harbor.S01E02.1080p.Japanese.Audio.WEB-DL.mkv", nil, []string{"en"}, false, "conflict", "conflict"},
		{"foreign audio in one file of a pack", pack, []string{"Synthetic.Harbor.S01E01.mkv", "Synthetic.Harbor.S01E02.French.Audio.mkv"}, []string{"en"}, false, "conflict", "conflict"},
		{"mixed-scope name", "Synthetic.Harbor.S01.Mixed.Audio.1080p", packFiles, []string{"en"}, false, "unknown_pack_audio", "unknown_pack_audio"},
		{"English dub", "Synthetic.Harbor.S01E02.English.Dub.1080p.mkv", nil, []string{"en"}, false, "english_dub", "english_dub"},
		{"receipt gone", episode, nil, []string{"en"}, true, "unknown_dub", "missing_receipt"},
	}
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, q, args...)
		require.NoError(t, err)
	}
	const identity = `{"id":"synthetic-reviewer","artifact_digest":"synthetic"}`
	hash := func(n int) []byte { return []byte(fmt.Sprintf("%020d", n)) }
	for n, tc := range cases {
		h, job, status := hash(n), fmt.Sprintf("job-%d", n), "single"
		if len(tc.files) > 0 {
			status = "multi"
		}
		exec(`INSERT INTO torrents(info_hash,name,size,private,files_status,files_count,created_at,updated_at) VALUES($1,$2,100,false,$3,$4,now(),now())`, h, tc.name, status, len(tc.files))
		for i, f := range tc.files {
			exec(`INSERT INTO torrent_files(info_hash,"index",path,size,created_at,updated_at) VALUES($1,$2,$3,50,now(),now())`, h, i, f)
		}
		if len(tc.languages) == 0 {
			exec(`INSERT INTO torrent_contents(info_hash,content_type,languages,published_at,created_at,updated_at) VALUES($1,'tv_show','[]',now(),now(),now())`, h)
		}
		for i, language := range tc.languages {
			id := fmt.Sprintf("w%d-%d", n, i)
			exec(`INSERT INTO content(type,source,id,title,original_language,adult,created_at,updated_at) VALUES('tv_show','tmdb',$1,'Synthetic Harbor',NULLIF($2,''),false,now(),now())`, id, language)
			exec(`INSERT INTO torrent_contents(info_hash,content_type,content_source,content_id,languages,published_at,created_at,updated_at) VALUES($1,'tv_show','tmdb',$2,'[]',now(),now(),now())`, h, id)
		}
		results, err := json.Marshal([]any{map[string]any{"result": map[string]any{
			"outcome": "completed", "processor": json.RawMessage(identity),
			"trace":    map[string]any{"audio_language": "english", "anime": true, "neural_heads": map[string]string{"category": "tv_show"}},
			"proposal": map[string]any{"language": map[string]any{"audio": []string{"en"}, "evidence": "metadata_claim"}},
		}}})
		require.NoError(t, err)
		exec(`INSERT INTO processor_applications(info_hash,job_id,input_revision,applied_revision,pipeline_revision,results) VALUES($1,$2,'a','a','a',$3)`, h, job, string(results))
		exec(`INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id) VALUES($1,'synthetic-reviewer',1,1,$2,true,'approved',$3)`, h, identity, job)
		if tc.noReceipt {
			exec(`DELETE FROM processor_applications WHERE info_hash=$1`, h)
		}
	}
	const storedSQL = `SELECT release_audio_v1 FROM processor_publication_reviews WHERE info_hash=$1`
	const judgeSQL = `SELECT publication_audio_for_review_v1(info_hash,job_id,processor_identity) FROM processor_publication_reviews WHERE info_hash=$1`
	const bodySQL = `SELECT pg_get_functiondef('publication_audio_for_review_v1(bytea,text,jsonb)'::regprocedure)`
	read := func(q string, args ...any) (out string) {
		t.Helper()
		require.NoError(t, db.QueryRowContext(ctx, q, args...).Scan(&out))
		return out
	}
	// xmin tells whether the migration wrote the row.
	const versionSQL = `SELECT xmin::text FROM processor_publication_reviews WHERE info_hash=$1`
	versions := map[int]string{}
	for n, tc := range cases {
		require.Equal(t, tc.before, read(storedSQL, hash(n)), tc.label)
		versions[n] = read(versionSQL, hash(n))
	}
	oldBody := read(bodySQL)

	_, err = provider.UpTo(ctx, 117)
	require.NoError(t, err)
	stored := map[int]string{}
	for n, tc := range cases {
		require.Equal(t, tc.after, read(judgeSQL, hash(n)), tc.label)
		want := tc.after
		if tc.noReceipt {
			want = tc.before
		}
		stored[n] = read(storedSQL, hash(n))
		require.Equal(t, want, stored[n], tc.label)
		require.Equal(t, want == tc.before, versions[n] == read(versionSQL, hash(n)), "%s: only a changed verdict is written", tc.label)
	}

	_, err = provider.DownTo(ctx, 116)
	require.NoError(t, err)
	require.Equal(t, oldBody, read(bodySQL))
	for n, tc := range cases {
		if !tc.noReceipt {
			require.Equal(t, tc.before, read(judgeSQL, hash(n)), tc.label)
		}
		require.Equal(t, stored[n], read(storedSQL, hash(n)), tc.label)
	}
}
