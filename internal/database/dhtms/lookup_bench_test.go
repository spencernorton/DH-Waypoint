package dhtms

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"
)

// BenchmarkLinkedCatalog exercises the real Unix socket, ranking, policy and
// hydration paths. The fixture is built outside the timed loop. Never target
// an existing server: generation builds replace a daemon's current index.
func BenchmarkLinkedCatalog(b *testing.B) { benchmarkCatalog(b, nil) }

// The search response omits files. Updating a season pack should not make
// subsequent queries copy its full file list for each candidate.
func BenchmarkUpdatedPacks(b *testing.B) {
	files := make([]BuildFileInput, 64)
	for i := range files {
		files[i] = BuildFileInput{Path: fmt.Sprintf("Season.01/Synthetic.Orbit.S01E%02d.1080p.WEB-DL.mkv", i+1), Size: 5000000, Extension: "mkv"}
	}
	benchmarkCatalog(b, files)
}

func benchmarkCatalog(b *testing.B, files []BuildFileInput) {
	b.Setenv("DH_TMSD_URL", "")
	client, _ := startTestDaemon(b)
	ctx := b.Context()
	const total = 100000
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	write := func(v any) {
		if err := enc.Encode(v); err != nil {
			b.Fatal(err)
		}
	}
	write(BuildHeaderLine{Kind: "header", PGLSN: 10, LeaseTTLMS: 300000, EstimatedDocs: total})
	for i := 1; i <= 1001; i++ {
		write(BuildCatalogLine{Kind: "catalog", EntityID: uint32(i), ContentType: 2, Source: "tmdb", ID: strconv.Itoa(i),
			Title: fmt.Sprintf("Synthetic Orbit %d", i), Year: 2020, AltIdentifiers: [][2]string{{"tvdb", strconv.Itoa(10000 + i)}, {"imdb", fmt.Sprintf("tt%07d", i)}}})
	}
	for j := 1; j <= total; j++ {
		entity := 2 + j%1000
		if j <= 6000 {
			entity = 1
		}
		write(BuildDocLine{Kind: "doc", InfoHashV1: fmt.Sprintf("%040x", j), Name: fmt.Sprintf("Synthetic.Orbit.%d.S01E%02d.1080p.WEB-DL", entity, 1+j%10), ContentType: 2, EntityID: uint32(entity), Year: 2020, PublishedEpoch: 1750000000 + uint32(j), AuthoritativePolicy: true, PubApproved: true})
	}
	if _, err := client.BuildGeneration(ctx, &data, -1); err != nil {
		b.Fatal(err)
	}
	for start := 1; start <= 1000; start += 100 {
		var docs []L0UpsertItem
		for j := start; j < start+100; j++ {
			docs = append(docs, L0UpsertItem{Files: files, InfoHashV1: fmt.Sprintf("%040x", j), Name: "Synthetic.Orbit.1.S01E01.1080p", ContentType: 2, EntityID: 1, Year: 2020, PublishedEpoch: 1751000000 + uint32(j*47%1001)})
		}
		if _, err := client.L0Upsert(ctx, L0UpsertRequest{Docs: docs, Sync: true}); err != nil {
			b.Fatal(err)
		}
	}
	one := uint16(1)
	for _, tc := range []struct {
		src, id, canonical string
		episode            *uint16
		want               int
	}{
		{"imdb", "tt0000001", "1", nil, 100},
		{"tmdb", "1", "1", nil, 100},
		{"tvdb", "10002", "2", &one, 94},
	} {
		b.Run(tc.src, func(b *testing.B) {
			req := LookupRequest{ContentType: 2, ContentSource: tc.src, ContentID: tc.id, Season: tc.episode, Episode: tc.episode, Tier: TierBase, LinkedOnly: true, Limit: 100, RequireV1: true}
			sample := latencySampler(b)
			for b.Loop() {
				start := time.Now()
				r, err := client.Lookup(ctx, req)
				sample(start)
				if err != nil {
					b.Fatal(err)
				}
				if len(r.Linked) != tc.want || len(r.Unlinked) != 0 {
					b.Fatalf("got %d linked and %d unlinked", len(r.Linked), len(r.Unlinked))
				}
				for i, h := range r.Linked {
					if h.ContentID != tc.canonical || i > 0 && h.PublishedEpoch > r.Linked[i-1].PublishedEpoch {
						b.Fatal("wrong entity or order")
					}
				}
			}
		})
	}
	if len(files) > 0 {
		b.Run("season", func(b *testing.B) {
			req := SearchRequest{Query: "orbit", Mode: ModeAnd, Tier: TierBase, Limit: 100, TVSeason: &one, TVEpisode: &one}
			sample := latencySampler(b)
			for b.Loop() {
				start := time.Now()
				r, err := client.Search(ctx, req)
				sample(start)
				if err != nil {
					b.Fatal(err)
				}
				if len(r.Docs) != 100 || len(r.Docs[0].Files) != 0 {
					b.Fatal("expected a full page without files")
				}
			}
		})
	}
}

func latencySampler(b *testing.B) func(time.Time) {
	// Bound sampling space even with a long -benchtime.
	times := make([]time.Duration, 0, 10000)
	b.Cleanup(func() {
		if len(times) > 0 {
			slices.Sort(times)
			b.ReportMetric(float64(times[len(times)/2].Microseconds()), "p50-us")
			b.ReportMetric(float64(times[len(times)*95/100].Microseconds()), "p95-us")
		}
	})
	return func(start time.Time) {
		if len(times) < cap(times) {
			times = append(times, time.Since(start))
		}
	}
}
