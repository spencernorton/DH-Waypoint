//go:build cataloglab

// Command runner compares independent catalogue lookups over local metadata.
// It neither trains nor authorizes a release. The JSON input has no answer field.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/admission"
	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab/ebooks"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab/index"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab/music"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab/spoken"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

type request struct {
	ID      string
	Input   lab.Input
	Entries []lab.Entry
	// Overflow must be set if retrieval dropped any work tied at the cutoff.
	Overflow bool
}
type report struct {
	ID                             string
	Stock, Indexed, IDs, Candidate lab.Result
	Candidates                     int
	ElapsedMicros                  int64
	LookupMicros                   int64
	Revision                       uint64
	Overflow                       bool
	FullTitleLookup                bool
}

func none(category, reason string) lab.Result {
	return lab.Result{Category: category, Confidence: "none", Reason: reason}
}

// Compare stock (no configured offline book index, no network) with the exact
// same mapper connected to the supplied snapshot. A new index and mapper per
// observation prevent a prior input or source version from warming the answer.
func stock(ctx context.Context, in lab.Input, entries []lab.Entry, index bool) lab.Result {
	cand := admission.MapCandidate{ContentType: model.ContentType(in.Category), Torrent: model.Torrent{Name: in.Name}}
	for i, f := range in.Files {
		if f.Size < 0 {
			return none(in.Category, "invalid_size")
		}
		cand.Torrent.Files = append(cand.Torrent.Files, model.TorrentFile{Path: f.Path, Index: uint(i), Size: uint(f.Size)})
	}
	book := &admission.BookCatalogMapper{}
	if index && in.Category == "ebook" {
		byWork := map[string]int{}
		var works []admission.LabBookWork
		for _, e := range entries {
			if e.Category != "ebook" || e.WorkID == "" {
				continue
			}
			i, ok := byWork[e.WorkID]
			if !ok {
				i = len(works)
				byWork[e.WorkID] = i
				works = append(works, admission.LabBookWork{ID: e.WorkID})
			}
			w := &works[i]
			w.Titles = append(append(w.Titles, e.Title), e.TitleAliases...)
			w.Authors = append(append(w.Authors, e.Creator), e.CreatorAliases...)
			for _, id := range e.IDs {
				if lab.IDKind(id.Kind) == "isbn" {
					w.ISBNs = append(w.ISBNs, id.Value)
				}
			}
		}
		book.OfflineIndex = admission.NewLabBookIndex(works)
	}
	m := &admission.CompositeCatalogMapper{Book: book}
	got, err := m.Map(ctx, cand)
	if errors.Is(err, admission.ErrFamilyMapperUnconfigured) {
		return none(in.Category, "not_routed")
	}
	if err != nil || got.Content.ID == "" {
		return none(in.Category, "unmatched")
	}
	return lab.Result{Category: in.Category, WorkID: got.Content.ID, Confidence: "stock", Evidence: []string{got.Strategy}}
}

func canonical(id lab.ID) lab.ID {
	id.Kind = lab.IDKind(id.Kind)
	id.Value = strings.ToLower(strings.TrimSpace(id.Value))
	if lab.IDKind(id.Kind) == "isbn" {
		id.Value, _ = parsers.ParseISBN(id.Value)
	}
	return id
}
func matches(e lab.Entry, id lab.ID) bool {
	if id.Value == "" {
		return false
	}
	for _, v := range e.IDs {
		if canonical(v) == id {
			return true
		}
	}
	same := func(s string) bool { return strings.EqualFold(s, id.Value) }
	switch id.Kind {
	case "mb_artist":
		return e.Category == "music" && same(e.CreatorID)
	case "mb_release_group":
		return e.Category == "music" && same(e.WorkID)
	case "mb_release":
		return e.Category == "music" && same(e.EditionID)
	case "mb_recording":
		return e.Category == "music" && slices.ContainsFunc(e.RecordingIDs, same)
	case "ol_work":
		return e.Category != "music" && same(e.WorkID)
	case "ol_edition":
		return e.Category != "music" && same(e.EditionID)
	}
	return false
}

// An ID can identify only its own level and its unambiguous parents.
// A recording has no unique release parent. Labelled IDs are observations,
// never the private catalogue keys of an expected result.
func explicit(in lab.Input, entries []lab.Entry) lab.Result {
	cat := in.Category
	ids := slices.Clone(in.IDs)
	if cat != "music" {
		texts := []string{in.Name}
		for _, f := range in.Files {
			texts = append(texts, f.Path)
		}
		for _, t := range texts {
			codes, _, bad := parsers.ExtractAllISBNsLab(t)
			if bad {
				return none(cat, "invalid_id")
			}
			for _, s := range codes {
				ids = append(ids, lab.ID{Kind: "isbn", Value: s})
			}
		}
	}
	out := none(cat, "no_explicit_id")
	for _, key := range ids {
		id := canonical(key)
		switch id.Kind {
		case "mb_artist", "mb_recording", "mb_release", "mb_release_group", "barcode":
			if cat != "music" {
				continue
			}
		case "isbn", "asin", "ol_work", "ol_edition", "librivox":
			if cat == "music" {
				continue
			}
		default:
			continue
		}
		var found bool
		add := func(p *string, s string) bool {
			if *p != "" && s != "" && *p != s {
				return false
			}
			if s != "" {
				*p = s
			}
			return true
		}
		for _, e := range entries {
			if !matches(e, id) {
				continue
			}
			if e.Category != cat {
				return none(cat, "id_shared_across_categories")
			}
			found = true
			if id.Kind == "mb_recording" {
				if !slices.Contains(out.RecordingIDs, id.Value) {
					out.RecordingIDs = append(out.RecordingIDs, id.Value)
				}
				continue
			}
			if !add(&out.CreatorID, e.CreatorID) {
				return none(cat, "conflicting_creator")
			}
			if id.Kind == "mb_artist" {
				continue
			}
			if !add(&out.WorkID, e.WorkID) {
				return none(cat, "conflicting_work")
			}
			if id.Kind == "ol_work" || id.Kind == "mb_release_group" || in.Truncated {
				continue
			}
			if !add(&out.EditionID, e.EditionID) {
				return none(cat, "conflicting_edition")
			}
		}
		if !found {
			return none(cat, "unresolved_id")
		}
		out.Evidence = append(out.Evidence, id.Kind)
	}
	if out.CreatorID != "" || out.WorkID != "" || out.EditionID != "" || len(out.RecordingIDs) > 0 {
		out.Confidence = "id"
		out.Reason = ""
	}
	return out
}

func evaluate(ctx context.Context, q request) (report, error) { return compare(ctx, q, true) }

func compare(ctx context.Context, q request, inline bool) (report, error) {
	in := q.Input
	if q.ID == "" || len(q.Entries) > 512 || len(in.Name) > 16384 || (in.Complete && in.Truncated) {
		return report{}, errors.New("invalid input or bound exceeded")
	}
	r := report{ID: q.ID, Candidates: len(q.Entries)}
	var mapper lab.Mapper
	switch in.Category {
	case "music":
		mapper = music.Map
	case "ebook":
		mapper = ebooks.Map
	case "audiobook":
		mapper = spoken.Map
	default:
		return report{}, errors.New("unsupported route")
	}
	r.Stock = stock(ctx, in, nil, false)
	r.Indexed = r.Stock
	if problem := lab.FileProblem(in.Category, in); problem != "" || q.Overflow {
		if problem == "" {
			problem = "incomplete_candidates"
		}
		r.IDs = none(in.Category, problem)
		r.Candidate = r.IDs
		if in.Category == "ebook" {
			r.Indexed = r.IDs
		}
		return r, nil
	}
	if inline && in.Category == "ebook" {
		r.Indexed = stock(ctx, in, q.Entries, true)
	}
	r.IDs = explicit(in, q.Entries)
	t := time.Now()
	r.Candidate = mapper(in, q.Entries)
	r.ElapsedMicros = time.Since(t).Microseconds()
	return r, nil
}

// lookup attaches the unmodified observation only to the current source.
func lookup(ctx context.Context, c index.Catalogue, q request) (report, error) {
	if c == nil {
		return evaluate(ctx, q)
	}
	if q.Overflow || q.Entries != nil {
		return report{}, errors.New("cannot mix inline and indexed sources")
	}
	t := time.Now()
	// A valid, catalogued ISBN needs all of its owners, including any
	// competing claims. An unrelated popular title must not crowd them
	// out. The mapper still checks title, author and edition conflicts.
	hit, byISBN, err := index.LookupISBN(ctx, c, q.Input, index.MaxLimit)
	if err == nil && !byISBN {
		hit, err = c.Lookup(ctx, q.Input, index.MaxLimit)
	}
	// Only a complete, delimited book title with its creator can
	// replace a cut-off general lookup. No candidate may be dropped
	// from the exact-title set, including rows with a conflicting ID.
	fullTitle := false
	if err == nil && !byISBN && hit.Overflow && q.Input.Category == "ebook" {
		matched, proved, e := index.LookupBookTitle(ctx, c, q.Input, index.MaxLimit)
		if e != nil {
			return report{}, e
		}
		if proved && !matched.Overflow && matched.Revision == hit.Revision {
			hit = matched
			fullTitle = true
		}
	}
	if err != nil {
		return report{}, err
	}
	elapsed := time.Since(t).Microseconds()
	q.Entries = hit.Entries
	q.Overflow = hit.Overflow
	r, err := compare(ctx, q, false)
	if err != nil {
		return report{}, err
	}
	// The optional index comparison must use only fields the existing
	// mapper sees. Do not select its candidates with a withheld ISBN, explicit
	// author, exact-title shortcut or any other extra catalogue input.
	if in := q.Input; in.Category == "ebook" && lab.FileProblem(in.Category, in) == "" {
		visible := lab.Input{Name: in.Name, Category: in.Category, Files: in.Files, Complete: in.Complete, Truncated: in.Truncated}
		general, err := c.Lookup(ctx, visible, index.MaxLimit)
		if err != nil {
			return report{}, err
		}
		if general.Revision != hit.Revision {
			return report{}, errors.New("catalogue changed between lookups")
		}
		if general.Overflow {
			r.Indexed = none(in.Category, "incomplete_candidates")
		} else {
			r.Indexed = stock(ctx, visible, general.Entries, true)
		}
	}
	if !c.Current(hit.Revision) {
		return report{}, errors.New("catalogue changed during match")
	}
	r.FullTitleLookup = fullTitle
	r.LookupMicros = elapsed
	r.Revision = hit.Revision
	r.Overflow = hit.Overflow
	return r, nil
}

func load(src io.Reader) (index.Catalogue, error) {
	dec := json.NewDecoder(src)
	dec.DisallowUnknownFields()
	var rows []lab.Entry
	for n := 1; ; n++ {
		var e lab.Entry
		err := dec.Decode(&e)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid entry %d", n)
		}
		rows = append(rows, e)
		if len(rows) > index.MaxEntries {
			return nil, errors.New("catalogue too large")
		}
	}
	c := index.New()
	if err := c.Replace(context.Background(), 1, rows); err != nil {
		return nil, err
	}
	return c, nil
}
func run(src io.Reader, dst io.Writer, c index.Catalogue) error {
	s := bufio.NewScanner(src)
	s.Buffer(make([]byte, 64*1024), 16<<20)
	enc := json.NewEncoder(dst)
	for n := 1; s.Scan(); n++ {
		dec := json.NewDecoder(bytes.NewReader(s.Bytes()))
		dec.DisallowUnknownFields()
		var q request
		if dec.Decode(&q) != nil || dec.Decode(new(any)) != io.EOF {
			return fmt.Errorf("invalid input at line %d", n)
		}
		r, err := lookup(context.Background(), c, q)
		if err != nil {
			return fmt.Errorf("line %d: %w", n, err)
		}
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return s.Err()
}
func main() {
	var c index.Catalogue
	switch len(os.Args) {
	case 1:
	case 2:
		f, err := os.Open(os.Args[1])
		if err != nil {
			fmt.Fprintln(os.Stderr, "cannot open catalogue")
			os.Exit(2)
		}
		c, err = load(f)
		f.Close()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: runner [catalogue.jsonl] < requests.jsonl")
		os.Exit(2)
	}
	if err := run(os.Stdin, os.Stdout, c); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
