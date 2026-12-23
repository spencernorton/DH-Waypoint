package dashstats

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestDefaultConfig(t *testing.T) {
	c := NewDefaultConfig()
	if !c.Enabled {
		t.Error("dashstats should default Enabled=true (read-only dashboard gauges)")
	}
	if c.Interval <= 0 {
		t.Errorf("Interval must be positive, got %v", c.Interval)
	}
}

// TestMatchQueryScope pins the operator decision (2026-06-26): the match figure
// counts movie/tv only (music/ebook/audiobook have no metadata source) over a
// 30-day window.
func TestMatchQueryScope(t *testing.T) {
	if !strings.Contains(matchQuery, "content_type IN ('movie', 'tv_show')") {
		t.Error("match query must restrict to movie/tv content types")
	}
	if !strings.Contains(matchQuery, "30 days") {
		t.Error("match query must use the 30-day window")
	}
	if !strings.Contains(matchQuery, "content_id IS NOT NULL") {
		t.Error("match query must count matched as content_id present")
	}
}

func TestGrabQueryOutcomes(t *testing.T) {
	for _, want := range []string{"outcome = 'success'", "outcome = 'failure'", "resolved_at IS NULL"} {
		if !strings.Contains(grabQuery, want) {
			t.Errorf("grab query missing %q", want)
		}
	}
}

// TestAltTitleQueryScope pins the coverage semantics: the universe is the same
// rows refresh-alt-titles targets (tmdb movie/tv_show/xxx), "checked" includes
// the zero-alt-titles marker, and the LIKE underscore is escaped so the prefix
// matches literally.
func TestAltTitleQueryScope(t *testing.T) {
	for _, want := range []string{
		"c.type IN ('movie', 'tv_show', 'xxx')",
		"c.source = 'tmdb'",
		"ca.key = 'alt_titles_checked'",
		`ca.key LIKE 'alt\_title:%'`,
	} {
		if !strings.Contains(altTitleQuery, want) {
			t.Errorf("alt-title query missing %q", want)
		}
	}
}

func TestAltTitleQueryPostgresCounts(t *testing.T) {
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("disposable PostgreSQL not configured")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err = conn.Exec(ctx, `
CREATE TEMP TABLE content (type text, source text, id text);
CREATE TEMP TABLE content_attributes (content_type text, content_source text, content_id text, source text, key text);
INSERT INTO content VALUES ('movie', 'tmdb', '1'), ('tv_show', 'tmdb', '1'), ('movie', 'tmdb', '2'),
 ('xxx', 'tmdb', '3'), ('movie', 'imdb', '2'), ('ebook', 'tmdb', '5');
INSERT INTO content_attributes VALUES ('movie', 'tmdb', '1', 'tmdb', 'alt_titles_checked'),
 ('tv_show', 'tmdb', '1', 'tmdb', 'alt_titles_checked'), ('tv_show', 'tmdb', '1', 'tmdb', 'alt_title:0'),
 ('tv_show', 'tmdb', '1', 'tmdb', 'alt_title:1'), ('movie', 'tmdb', '2', 'imdb', 'id'),
 ('xxx', 'tmdb', '3', 'tmdb', 'alt_title:0'), ('movie', 'imdb', '2', 'tmdb', 'alt_title:0'),
 ('ebook', 'tmdb', '5', 'tmdb', 'alt_title:0')`); err != nil {
		t.Fatal(err)
	}
	var total, checked, withAlt int
	if err = conn.QueryRow(ctx, altTitleQuery).Scan(&total, &checked, &withAlt); err != nil {
		t.Fatal(err)
	}
	if total != 4 || checked != 3 || withAlt != 2 {
		t.Errorf("got %d titles, %d checked, %d with alternate titles, want 4, 3, 2", total, checked, withAlt)
	}
}

func TestCollectorsCount(t *testing.T) {
	if got := len(NewMetrics().Collectors()); got != 10 {
		t.Errorf("expected 10 gauges, got %d", got)
	}
}

// TestIndexerGrabQueryScope pins the north-star KPI framing: webhook_grab
// evidence over a 30-day window, DH-Waypoint wins matched by indexer substring,
// raw counts only (the dashboard computes the ratio).
func TestIndexerGrabQueryScope(t *testing.T) {
	for _, want := range []string{
		"source_kind = 'webhook_grab'",
		"30 days",
		`raw_payload->'release'->>'indexer' ILIKE '%dh-waypoint%'`,
	} {
		if !strings.Contains(indexerGrabQuery, want) {
			t.Errorf("indexer grab query missing %q", want)
		}
	}
}
