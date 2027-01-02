//go:build cataloglab

package credits

import (
	"context"
	"github.com/spencernorton/DH-Waypoint/internal/database/fts"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

type capture struct {
	torznab.Client
	seen []torznab.SearchRequest
}

func (c *capture) Search(_ context.Context, r torznab.SearchRequest) (torznab.SearchResult, error) {
	c.seen = append(c.seen, r)
	return torznab.SearchResult{}, nil
}
func TestAudioLiteral(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ author, title, out string }{
		{"Enna Harrow, Jr.", "Winter! A Passage", "Enna Harrow Jr Winter A Passage"},
		{"Mae & Leto", "Cloud | Meadow", "Mae Leto Cloud Meadow"},
		{"", "! !", ""}, {"...", "Air", ""},
	} {
		c := &capture{}
		a := AudioFields{c}
		r := torznab.SearchRequest{Type: torznab.FunctionAudio, Author: tc.author, Title: tc.title}
		_, err := a.Search(ctx, r)
		require.NoError(t, err)
		if tc.out == "" {
			require.Empty(t, c.seen)
			continue
		}
		require.Len(t, c.seen, 1)
		require.Equal(t, tc.out, c.seen[0].Query)
		require.Equal(t, []int{3030}, c.seen[0].Cats)
		r.Query = "north | west"
		r.Cats = []int{7070}
		_, err = a.Search(ctx, r)
		require.NoError(t, err)
		require.Equal(t, "(north | west) "+tc.out, c.seen[1].Query)
		require.Equal(t, r.Cats, c.seen[1].Cats)
		r.Type = torznab.FunctionMusic
		_, err = a.Search(ctx, r)
		require.NoError(t, err)
		require.Equal(t, r, c.seen[2])
	}
}

func TestActualParse(t *testing.T) {
	ctx := context.Background()
	for _, field := range []string{"ǃAru Vale", "ǀXam Road", "път", "林", "林木", "Pine!", "Sun | Moon", "Enna Harrow, Jr."} {
		c := &capture{}
		r := torznab.SearchRequest{Type: torznab.FunctionAudio, Author: field, Title: "Blue Sky"}
		_, err := (AudioFields{c}).Search(ctx, r)
		require.NoError(t, err)
		require.Len(t, c.seen, 1, field)
		got := c.seen[0].Query
		require.Equal(t, fts.AppQueryToTsquery(strings.NewReplacer("!", " ", "|", " ", ",", " ", ".", " ").Replace(field))+" & blue & sky", fts.AppQueryToTsquery(got), field)
		for _, v := range fts.TokenizeFlat(field) {
			require.Contains(t, fts.AppQueryToTsquery(got), v)
		}
	}
	for _, bad := range []string{"north) | (west", "north | (west", "north | west)", "(\"open)", strings.Repeat("(", 33) + "x" + strings.Repeat(")", 33), "! |"} {
		c := &capture{}
		_, err := (AudioFields{c}).Search(ctx, torznab.SearchRequest{Type: torznab.FunctionAudio, Author: "Enna Harrow", Query: bad})
		require.NoError(t, err)
		require.Empty(t, c.seen, bad)
	}
}

func TestAudioNames(t *testing.T) {
	for _, tc := range []struct{ in, out string }{
		{"Jo\u0308rn", "Jörn"}, {"Mae-Lin", "Mae Lin"}, {strings.Repeat("a", 2048), ""},
	} {
		c := &capture{}
		_, err := (AudioFields{c}).Search(context.Background(), torznab.SearchRequest{Type: torznab.FunctionAudio, Author: tc.in})
		require.NoError(t, err)
		if tc.out == "" {
			require.Empty(t, c.seen)
			continue
		}
		require.Len(t, c.seen, 1)
		require.Equal(t, tc.out, c.seen[0].Query)
	}
}
