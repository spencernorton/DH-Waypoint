package search

import (
	"context"
	"strings"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestContentAttributesPostgresBelongToTheirTitle(t *testing.T) {
	f := newAdultServingPostgresFixture(t)
	ctx := context.Background()
	_, err := f.pool.Exec(ctx, `
INSERT INTO metadata_sources (key, name) VALUES ('tmdb', 'TMDB'), ('imdb', 'IMDb') ON CONFLICT DO NOTHING;
INSERT INTO content (type, source, id, title, adult) VALUES
  ('movie', 'tmdb', '7100', 'Synthetic Film', false), ('tv_show', 'tmdb', '7100', 'Synthetic Show', false),
  ('movie', 'imdb', '7100', 'Synthetic Import', false), ('movie', 'tmdb', '7101', 'Synthetic Blank', false);
INSERT INTO content_attributes (content_type, content_source, content_id, source, key, value) VALUES
  ('movie', 'tmdb', '7100', 'imdb', 'id', 'tt7100001'), ('tv_show', 'tmdb', '7100', 'imdb', 'id', 'tt7100002'),
  ('tv_show', 'tmdb', '7100', 'tmdb', 'alt_title:0', 'Synthetic Series'), ('movie', 'imdb', '7100', 'tmdb', 'id', '7100');
INSERT INTO torrents (info_hash, name, size) VALUES (decode(repeat('7a', 20), 'hex'), 'Synthetic.Film.1080p', 1073741824);
INSERT INTO torrent_contents (id, info_hash, content_type, content_source, content_id, search_string) VALUES
  ('attributes-1', decode(repeat('7a', 20), 'hex'), 'movie', 'tmdb', '7100', 'synthetic film');`)
	require.NoError(t, err)
	refs := []model.ContentRef{
		{Type: model.ContentTypeMovie, Source: "tmdb", ID: "7100"}, {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "7100"},
		{Type: model.ContentTypeMovie, Source: "imdb", ID: "7100"}, {Type: model.ContentTypeMovie, Source: "tmdb", ID: "7101"},
	}
	load := func(options ...query.Option) (values map[string][]string, sources map[string]string) {
		result, err := f.serving(t, false).Content(ctx, append(options, query.Where(ContentCanonicalIdentifierCriteria(refs...)))...)
		require.NoError(t, err)
		require.Len(t, result.Items, len(refs))
		values, sources = map[string][]string{}, map[string]string{}
		for _, item := range result.Items {
			for _, a := range item.Attributes {
				values[item.Title] = append(values[item.Title], a.Value)
				sources[a.Value] = a.MetadataSource.Name
			}
		}
		return values, sources
	}

	for _, options := range [][]query.Option{{ContentAttributesOnly()}, {ContentDefaultPreload(), ContentDefaultHydrate()}} {
		values, sources := load(options...)
		require.Len(t, values, 3)
		require.Equal(t, []string{"tt7100001"}, values["Synthetic Film"])
		require.ElementsMatch(t, []string{"tt7100002", "Synthetic Series"}, values["Synthetic Show"])
		require.Equal(t, []string{"7100"}, values["Synthetic Import"])
		if len(options) > 1 {
			require.Equal(t, "IMDb", sources["tt7100002"])
		}
	}

	hash, err := protocol.ParseInfoHash(strings.Repeat("7a", 20))
	require.NoError(t, err)
	for _, page := range []struct {
		hydrate    query.Option
		attributes int
	}{
		{HydrateTorrentContentContent(), 1},
		{HydrateTorrentContentContentAttributesOnly(), 1},
		{HydrateTorrentContentContentWithoutAttributes(), 0},
	} {
		result, err := f.serving(t, false).TorrentContent(ctx, page.hydrate, query.Where(TorrentContentInfoHashCriteria(hash)))
		require.NoError(t, err)
		require.Len(t, result.Items, 1)
		require.Equal(t, "Synthetic Film", result.Items[0].Content.Title)
		require.Len(t, result.Items[0].Content.Attributes, page.attributes)
		require.Empty(t, result.Items[0].TorrentContent.Tsv)
	}
}
