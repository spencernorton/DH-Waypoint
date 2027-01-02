//go:build cataloglab

package admission

import (
	"context"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

func TestLabBookIndexThroughMapper(t *testing.T) {
	works := []LabBookWork{
		{ID: "W2", Titles: []string{"Salt Gate"}, Authors: []string{"Ann Vale"}},
		{ID: "W1", Titles: []string{"Night Ferry", "Nachtfähre"}, Authors: []string{"Ann Vale"}},
	}
	cand := MapCandidate{ContentType: model.ContentTypeEbook, Torrent: model.Torrent{Name: "Ann Vale - Nachtfähre.epub"}}
	m := &BookCatalogMapper{OfflineIndex: NewLabBookIndex(works)}
	got, err := m.Map(context.Background(), cand)
	if err != nil || got.Content.ID != "W1" || got.Strategy != "book_offline" {
		t.Fatalf("alias through Map = %+v, %v", got, err)
	}
	// ResolveBookLab sees a changed catalogue at once.
	info := parsers.ParseEbook(cand.Torrent.Name, nil)
	works[1].ID = "W9"
	if id, _, err := ResolveBookLab(context.Background(), NewLabBookIndex(works), info); err != nil || id != "W9" {
		t.Fatalf("changed catalogue = %q, %v", id, err)
	}
	works = append(works, LabBookWork{ID: "W10", Titles: []string{"Nachtfähre"}, Authors: []string{"Ann Vale"}})
	if id, _, err := ResolveBookLab(context.Background(), NewLabBookIndex(works), info); err != nil || id != "" {
		t.Fatalf("two equal works = %q, %v", id, err)
	}
}

func TestLabBookPack(t *testing.T) {
	for name, want := range map[string]bool{
		"Ann Vale - [Ferry Trilogy 02] - Salt Gate":   false,
		"Salt Gate (Ferry Trilogy, Book 2)":           false,
		"Ann Vale - Ferry Trilogy":                    true,
		"Ann Vale - Ferry Trilogy 1-3":                true,
		"Ann Vale - Ferry Files Books 1 to 4":         true,
		"Ann_Vale_Collection":                         true,
		"Ann Vale - Three Novels":                     true,
		"Ann Vale - Night Ferry (1999) (2nd edition)": false,
	} {
		if got := IsBookPackLab(name); got != want {
			t.Errorf("IsBookPackLab(%q) = %v", name, got)
		}
	}
}
