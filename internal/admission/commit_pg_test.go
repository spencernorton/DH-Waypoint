package admission

import (
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/stretchr/testify/require"
)

func TestBackfillContentAttributeKeys(t *testing.T) {
	c := model.Content{
		Type:   model.ContentTypeMovie,
		Source: "tmdb",
		ID:     "12345",
		Attributes: []model.ContentAttribute{
			{Source: "imdb", Key: "id", Value: "tt13414318"},
			{Source: "tmdb", Key: "poster_path", Value: "/poster.jpg"},
		},
	}
	attrs := normalizeContentAttributes(c)
	require.Len(t, attrs, 2)
	for _, a := range attrs {
		require.Equal(t, model.ContentTypeMovie, a.ContentType)
		require.Equal(t, "tmdb", a.ContentSource)
		require.Equal(t, "12345", a.ContentID)
	}
	// Original slice must not be mutated in place.
	require.Empty(t, c.Attributes[0].ContentSource)
	require.Empty(t, c.Attributes[0].ContentID)
}
