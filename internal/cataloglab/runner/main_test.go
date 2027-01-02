//go:build cataloglab

package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab/index"
)

func TestOutsideRouting(t *testing.T) {
	for _, cat := range []string{"music", "audiobook", "ebook"} {
		in := lab.Input{Category: cat, Name: "Marigold Stairs - Fog and Fins"}
		got, err := evaluate(context.Background(), request{ID: "one", Input: in})
		if err != nil || got.Stock.WorkID != "" || (cat != "ebook") != (got.Stock.Reason == "not_routed") || got.Candidate.WorkID != "" {
			t.Fatalf("%s %v %v", cat, got, err)
		}
	}
}

func TestEditionReimport(t *testing.T) {
	for _, c := range []struct{ category, kind, code string }{{"music", "mb_release", "release-marigold"}, {"audiobook", "librivox", "808"}, {"ebook", "isbn", "9781234567897"}} {
		t.Run(c.category, func(t *testing.T) {
			ctx := context.Background()
			source := index.New()
			in := lab.Input{Category: c.category, IDs: []lab.ID{{Kind: c.kind, Value: c.code}}, Complete: true}
			e := lab.Entry{Category: c.category, Title: "Orange Tidebreak", Creator: "Opal Fairwing", WorkID: "OL7001W", EditionID: "OL7101M", CreatorID: "creator", IDs: in.IDs}
			if c.category == "audiobook" {
				e.Format = "mp3"
			}
			if c.category == "ebook" {
				e.Format = "epub"
			}
			if c.category == "music" {
				e.EditionID = c.code
			}
			q := request{ID: "x", Input: in}
			for _, revision := range []uint64{1, 1, 2, 3} {
				entries := []lab.Entry{e}
				if revision == 2 {
					entries = nil
				}
				if revision == 3 {
					e.WorkID = "OL7002W"
					entries[0] = e
				}
				if err := source.Replace(ctx, revision, entries); err != nil {
					t.Fatal(err)
				}
				got, err := lookup(ctx, source, q)
				if err != nil || got.Revision != revision {
					t.Fatal(got, err)
				}
				if revision == 2 {
					if got.Candidate.WorkID != "" || got.IDs.WorkID != "" {
						t.Fatal("stale mapping", got)
					}
				} else if got.Candidate.WorkID != e.WorkID || got.IDs.WorkID != e.WorkID || got.Candidate.EditionID != e.EditionID {
					t.Fatal("not resolved", got)
				}
			}
		})
	}
}
func TestLimitsAndHiddenLabels(t *testing.T) {
	var out bytes.Buffer
	if run(strings.NewReader("{\"ID\":\"one\",\"Input\":{\"Category\":\"ebook\"},\"Expected\":\"not an observation\"}\n"), &out, nil) == nil || out.Len() > 0 {
		t.Fatal("answer field accepted")
	}
	for _, name := range []string{"a.sh", "a.zip", "a.exe", "c.PS1", "q.URL", "x.mkv", "disc.jpg", "../path.epub", "nested.rar/title.epub", "title.opf"} {
		in := lab.Input{Category: "ebook", IDs: []lab.ID{{Kind: "isbn", Value: "9781234567897"}}, Files: []lab.File{{Path: name, Size: 50}}}
		got, err := evaluate(context.Background(), request{ID: "x", Input: in, Entries: []lab.Entry{{Category: "ebook", WorkID: "OL7001W", IDs: in.IDs}}})
		if err != nil || got.IDs.WorkID != "" || got.Candidate.Reason != "unsupported_file" {
			t.Fatal(name, got, err)
		}
	}
	r, err := evaluate(context.Background(), request{ID: "one", Overflow: true, Input: lab.Input{Category: "music"}})
	if err != nil || r.Candidate.Reason != "incomplete_candidates" {
		t.Fatal(r, err)
	}
}
func TestRecordingDoesNotProveEdition(t *testing.T) {
	in := lab.Input{Category: "music", IDs: []lab.ID{{Kind: "mb_recording", Value: "recording-seven"}}}
	e := lab.Entry{Category: "music", WorkID: "rg", EditionID: "ed", RecordingIDs: []string{"recording-seven"}, Tracks: []string{"Birdstone Track"}}
	r := explicit(in, []lab.Entry{e})
	if r.EditionID != "" || r.WorkID != "" || len(r.RecordingIDs) != 1 {
		t.Fatal(r)
	}
}

func TestDisputeNoBaselineSelectionByISBN(t *testing.T) {
	ctx := t.Context()
	source := index.New()
	ids := []lab.ID{{Kind: "isbn", Value: "9781234567897"}}
	in := lab.Input{Name: "Opal Fairwing - Orange Tidebreak", Category: "ebook", Complete: true, IDs: ids}
	e := lab.Entry{Category: "ebook", Title: "Orange Tidebreak", Creator: "Opal Fairwing", WorkID: "OL701W", EditionID: "OL710M", IDs: ids, Format: "epub"}
	rows := []lab.Entry{e}
	for i := range index.MaxLimit {
		c := e
		c.Creator = "Curtis Pine"
		c.IDs = nil
		c.WorkID = fmt.Sprintf("OL1%05dW", i)
		c.EditionID = fmt.Sprintf("OL2%05dM", i)
		rows = append(rows, c)
	}
	if err := source.Replace(ctx, 1, rows); err != nil {
		t.Fatal(err)
	}
	got, err := lookup(ctx, source, request{ID: "x", Input: in})
	if err != nil || got.Candidate.EditionID != e.EditionID || got.Indexed.WorkID != "" || got.Indexed.Reason != "incomplete_candidates" {
		t.Fatal(got, err)
	}
}
