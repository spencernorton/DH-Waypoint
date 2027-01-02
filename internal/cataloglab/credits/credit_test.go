//go:build cataloglab

package credits

import (
	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestCreditFromCatalogue(t *testing.T) {
	for _, cat := range []string{"music", "ebook", "audiobook"} {
		e := lab.Entry{WorkID: "w1", Category: cat, EditionID: "e1", CreatorID: "c1", Creator: "Sienna Attic", Title: "Northern Track"}
		m := lab.Result{WorkID: "w1", Category: cat, CreatorID: "c1", Confidence: "medium"}
		c := model.Content{ID: "w1", Source: "catalogue", Type: model.ContentType(cat), Title: e.Title}
		n := 1
		if cat == "music" {
			n = 2
		}
		other := e
		other.Creator = "Unknown\tName"
		require.Error(t, Apply(&c, other, m))
		require.Empty(t, c.Attributes)
		c.OriginalTitle = model.NewNullString("Southern Track")
		require.Error(t, Apply(&c, e, m))
		c.OriginalTitle = model.NewNullString(c.Title)
		c.UpdateTsv()
		initial := c.Tsv.Copy()
		require.NoError(t, Apply(&c, e, m))
		require.NotEqual(t, initial, c.Tsv)
		require.Len(t, c.Attributes, n)
		require.Equal(t, e.Title, c.Title)
		expected := c.Tsv.Copy()
		c.UpdateTsv()
		require.Equal(t, expected, c.Tsv)
		require.Contains(t, c.Tsv, "sienna")
		for _, key := range []string{"series", "id", "artist", "author", model.AltTitleAttributePrefix + "other"} {
			d := c
			d.Attributes = append([]model.ContentAttribute(nil), c.Attributes...)
			a := d.Attributes[0]
			a.Key = key
			a.Value = "Elsewhere"
			d.Attributes = append(d.Attributes, a)
			require.Error(t, Apply(&d, e, m))
			require.Equal(t, expected, d.Tsv)
		}
		require.NoError(t, Apply(&c, e, m))
		require.Len(t, c.Attributes, n)
		require.Equal(t, expected, c.Tsv)
		for _, change := range []func(*lab.Entry){
			func(x *lab.Entry) { x.WorkID = "w2" }, func(x *lab.Entry) { x.Category = "movie" }, func(x *lab.Entry) { x.CreatorID = "other" },
			func(x *lab.Entry) { x.Creator = "Another" }, func(x *lab.Entry) { x.Title = "New" }, func(x *lab.Entry) { x.Creator = "Unknown\tName" },
		} {
			other := e
			change(&other)
			require.Error(t, Apply(&c, other, m))
			require.Equal(t, expected, c.Tsv)
			require.Len(t, c.Attributes, n)
		}
		m.EditionID = "other"
		require.Error(t, Apply(&c, e, m))
		m.EditionID = "e1"
		m.Confidence = "none"
		require.Error(t, Apply(&c, e, m))
		require.Equal(t, expected, c.Tsv)
	}
}

func TestSearchableCredit(t *testing.T) {
	for _, tc := range []struct {
		credit string
		ok     bool
	}{
		{"???", false}, {strings.Repeat("a", 2048), false}, {strings.Repeat("a", 2047), true}, {"Jo\u0308rn", true},
	} {
		e := lab.Entry{Category: "audiobook", WorkID: "fixture", Title: "Quarry Tune", Creator: tc.credit}
		c := model.Content{Type: model.ContentType(e.Category), ID: e.WorkID, Title: e.Title, Source: "catalogue"}
		// A proven work need not identify one edition or an authority identifier.
		err := Apply(&c, e, lab.Result{Category: e.Category, WorkID: e.WorkID, Confidence: "medium"})
		if !tc.ok {
			require.Error(t, err)
			require.Empty(t, c.Attributes)
			continue
		}
		require.NoError(t, err)
		if tc.credit == "Jo\u0308rn" {
			require.Equal(t, "Jörn", c.Attributes[0].Value)
			require.Contains(t, c.Tsv, "jorn")
		}
	}
}
