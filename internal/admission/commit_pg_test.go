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

func TestMappedReleaseDate(t *testing.T) {
	t.Parallel()
	mapped := MappedResult{Content: model.Content{Type: model.ContentTypeTvShow, ReleaseYear: 2019}}
	mapped.Attributes.Date = model.Date{Year: 2026}
	full := model.NewDateFromParts(2026, 12, 10)
	for _, tc := range []struct {
		name string
		want model.Date
	}{
		{"Synthetic.Nightly.2026.12.10.1080p", full},
		{"2026-12-10 Nightly", full},
		{"Synthetic_Nightly_2026_12_10", full},
		{"Nightly 2026 12 10 WEB", full},
		{"Nightly.2024.02.29", model.NewDateFromParts(2024, 2, 29)},
		{"Nightly.2026.02.29", model.Date{}},
		{"Nightly.1900.02.29", model.Date{}},
		{"Nightly.2026.13.01", model.Date{}},
		{"Nightly.2026-12.10", model.Date{}},
		{"Nightly.2026_12 10", model.Date{}},
		{"Nightly.2026.12.10.2026.12.11", model.Date{}},
		{"Nightly.10.12.2026", model.Date{}},
		{"Nightly.2026.12.101", model.Date{}},
		{"Nightly.S2026E10", model.Date{}},
		{"Nightly.2026", model.Date{}},
		{"Nightly", model.Date{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mappedReleaseDate(&mapped, tc.name)
			require.Equal(t, tc.want, got)
			if tc.want.IsNil() {
				value, err := got.Value()
				require.NoError(t, err)
				require.Nil(t, value)
			}
		})
	}
	mapped.Attributes.Episodes = model.Episodes{2: {3: {}}}
	require.True(t, mappedReleaseDate(&mapped, "Nightly.S02E03.2026.12.10").IsNil())
	mapped.Attributes.Episodes = model.Episodes{2: {}}
	require.True(t, mappedReleaseDate(&mapped, "Nightly.S02.2026.12.10").IsNil())
	mapped.Attributes.Date = full
	require.Equal(t, full, mappedReleaseDate(&mapped, "Nightly.2026.12.11"))
	mapped.Content.Type = model.ContentTypeMovie
	mapped.Attributes.Episodes = nil
	mapped.Attributes.Date = model.Date{Year: 2019}
	require.Equal(t, mapped.Attributes.Date, mappedReleaseDate(&mapped, "Nightly.2026.12.10"))
}
