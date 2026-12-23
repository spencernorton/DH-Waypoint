// Package compact trims what the catalogue keeps in PostgreSQL: it drops or
// restores the indexes DH-TMS makes unnecessary, and rewrites tables in
// info-hash order.
package compact

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// searchIndexes serve requests that PostgreSQL sorts by seeders, size or name,
// or filters by language or quality. Six of them hold seeder or leecher
// counts, so every count update has to write index entries while they exist.
// The indexes for text, catalogue IDs and newest releases are not listed:
// PostgreSQL needs those to answer searches while DH-TMS is unavailable.
var searchIndexes = []string{
	`torrent_contents_seeders_idx ON torrent_contents (seeders)`,
	`torrent_contents_seeders_coalesce_idx ON torrent_contents (COALESCE(seeders, -1))`,
	`torrent_contents_leechers_idx ON torrent_contents (leechers)`,
	`torrent_contents_leechers_coalesce_idx ON torrent_contents (COALESCE(leechers, -1))`,
	`torrent_contents_matched_seeder_page_idx ON torrent_contents (COALESCE(seeders, -1) DESC, info_hash DESC) INCLUDE (content_type, content_source, content_id) WHERE content_id IS NOT NULL`,
	`torrent_contents_content_group_idx ON torrent_contents (content_type, content_source, content_id, COALESCE(seeders, -1) DESC, info_hash) WHERE content_id IS NOT NULL`,
	`torrent_contents_coalesce_idx ON torrent_contents (COALESCE(files_count, 0))`,
	`torrent_contents_size_idx ON torrent_contents (size)`,
	`torrent_contents_release_group_idx ON torrent_contents (release_group)`,
	`torrent_contents_video_resolution_idx ON torrent_contents (video_resolution)`,
	`torrent_contents_video_source_idx ON torrent_contents (video_source)`,
	`torrent_contents_video_codec_idx ON torrent_contents (video_codec)`,
	`torrent_contents_video_modifier_idx ON torrent_contents (video_modifier)`,
	`torrent_contents_video_3d_idx ON torrent_contents (video_3d)`,
	`torrent_contents_content_type_languages_idx ON torrent_contents USING gin (content_type, languages)`,
	`torrent_contents_episode_keys_idx ON torrent_contents USING gin (torrent_contents_episode_keys(content_type, content_source, content_id, episodes)) WHERE content_id IS NOT NULL AND episodes IS NOT NULL`,
	`torrents_name_idx ON torrents (name)`,
	`torrents_name_trgm_v2_idx ON torrents USING gin (name gin_trgm_ops)`,
	`torrents_extension_idx ON torrents (extension)`,
	`torrents_files_status_idx ON torrents (files_status)`,
	`content_attributes_key_idx ON content_attributes (key)`,
	`content_attributes_source_key_idx ON content_attributes (source, key)`,
}

// Index is one search index and the space it takes. A missing index has no
// bytes and is not valid.
type Index struct {
	Name  string `json:"name"`
	Bytes int64  `json:"bytes"`
	Valid bool   `json:"valid"`
}

// SearchIndexes reports every search index, including missing ones.
func SearchIndexes(ctx context.Context, pool *pgxpool.Pool) ([]Index, error) {
	out := make([]Index, 0, len(searchIndexes))
	for _, definition := range searchIndexes {
		name, _, _ := strings.Cut(definition, " ")
		index := Index{Name: name}
		err := pool.QueryRow(ctx, `SELECT pg_relation_size(indexrelid), indisvalid FROM pg_index WHERE indexrelid = to_regclass($1)`, name).
			Scan(&index.Bytes, &index.Valid)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		out = append(out, index)
	}
	return out, nil
}

// DropSearchIndexes removes the search indexes without blocking reads or writes.
func DropSearchIndexes(ctx context.Context, pool *pgxpool.Pool) error {
	for _, definition := range searchIndexes {
		name, _, _ := strings.Cut(definition, " ")
		if _, err := pool.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+name); err != nil {
			return fmt.Errorf("drop %s: %w", name, err)
		}
	}
	return nil
}

// RestoreSearchIndexes builds the missing search indexes without blocking reads
// or writes. An index left invalid by an interrupted build is built again.
func RestoreSearchIndexes(ctx context.Context, pool *pgxpool.Pool) error {
	current, err := SearchIndexes(ctx, pool)
	if err != nil {
		return err
	}
	for i, index := range current {
		if index.Valid {
			continue
		}
		if _, err = pool.Exec(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+index.Name); err != nil {
			return fmt.Errorf("drop %s: %w", index.Name, err)
		}
		if _, err = pool.Exec(ctx, `CREATE INDEX CONCURRENTLY `+searchIndexes[i]); err != nil {
			return fmt.Errorf("create %s: %w", index.Name, err)
		}
	}
	return nil
}

// hashTables are read and written by info hash. Where fill is set, the seed
// refresh updates rows in place: the free part of each page lets PostgreSQL put
// the new version of a row beside the old one and leave the indexes alone.
var hashTables = []struct {
	name string
	fill int
}{
	{"torrent_tracker_seeds", 88},
	{"torrents_torrent_sources", 90},
	{"torrent_contents", 85},
	{"torrent_tags", 0},
	{"torrents", 0},
	{"torrent_file_bundles", 0},
	{"processor_publication_sources", 0},
	{"processor_publication_reviews", 0},
	{"processor_applications", 0},
}

// Rewrite is the result for one table.
type Rewrite struct {
	Table       string  `json:"table"`
	BytesBefore int64   `json:"bytes_before"`
	BytesAfter  int64   `json:"bytes_after"`
	Seconds     float64 `json:"seconds"`
}

// RewriteTables rewrites the named tables, or all hash tables when none are
// named, in info-hash order. Neighbouring hashes then share pages, so a refresh
// or an export touches far fewer of them, and space left by old rows goes back
// to the operating system. A table cannot be read or written while it is being
// rewritten. lockTimeout bounds how long a rewrite waits to start.
func RewriteTables(ctx context.Context, pool *pgxpool.Pool, names []string, lockTimeout time.Duration, done func(Rewrite)) error {
	for _, name := range names {
		if !slices.ContainsFunc(hashTables, func(t struct {
			name string
			fill int
		}) bool {
			return t.name == name
		}) {
			return fmt.Errorf("%s is not a table this command rewrites", name)
		}
	}
	for _, table := range hashTables {
		if len(names) > 0 && !slices.Contains(names, table.name) {
			continue
		}
		result, err := rewrite(ctx, pool, table.name, table.fill, lockTimeout)
		if err != nil {
			return fmt.Errorf("rewrite %s: %w", table.name, err)
		}
		done(result)
	}
	return nil
}

func rewrite(ctx context.Context, pool *pgxpool.Pool, table string, fill int, lockTimeout time.Duration) (Rewrite, error) {
	started := time.Now()
	out := Rewrite{Table: table}
	size := func(into *int64) error {
		return pool.QueryRow(ctx, `SELECT pg_total_relation_size($1::regclass)`, table).Scan(into)
	}
	if err := size(&out.BytesBefore); err != nil {
		return out, err
	}
	// The unique index that starts with info_hash if there is one, else any.
	var index string
	if err := pool.QueryRow(ctx, `SELECT i.indexrelid::regclass::text FROM pg_index i
 JOIN pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=i.indkey[0]
 JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_am m ON m.oid=c.relam
 WHERE i.indrelid=$1::regclass AND a.attname='info_hash' AND m.amname='btree' AND i.indisvalid AND i.indpred IS NULL
 ORDER BY i.indisunique DESC, i.indnatts LIMIT 1`, table).Scan(&index); err != nil {
		return out, err
	}
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, fmt.Sprintf("%dms", lockTimeout.Milliseconds())); err != nil {
			return err
		}
		// Taking the final lock first avoids an upgrade that could deadlock.
		if _, err := tx.Exec(ctx, `LOCK TABLE `+table+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
		if fill > 0 {
			if _, err := tx.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s SET (fillfactor=%d)`, table, fill)); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `CLUSTER `+table+` USING `+index)
		return err
	})
	if err != nil {
		return out, err
	}
	// A rewrite leaves no visibility map, which index-only scans rely on.
	if _, err = pool.Exec(ctx, `VACUUM (ANALYZE) `+table); err != nil {
		return out, err
	}
	out.Seconds = time.Since(started).Seconds()
	return out, size(&out.BytesAfter)
}
