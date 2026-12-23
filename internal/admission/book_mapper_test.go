package admission

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/openlibrary"
	"github.com/stretchr/testify/require"
)

type stubOpenLibrary struct {
	mu          sync.Mutex
	byISBN      map[string]openlibrary.Work
	searchRes   []openlibrary.Work
	isbnCalls   atomic.Int32
	searchCalls atomic.Int32
	delay       time.Duration
}

func (s *stubOpenLibrary) LookupByISBN(ctx context.Context, isbn string) (openlibrary.Work, error) {
	s.isbnCalls.Add(1)
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return openlibrary.Work{}, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if w, ok := s.byISBN[isbn]; ok {
		return w, nil
	}
	return openlibrary.Work{}, openlibrary.ErrNotFound
}

func (s *stubOpenLibrary) Search(ctx context.Context, title, author string, year int) ([]openlibrary.Work, error) {
	s.searchCalls.Add(1)
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]openlibrary.Work(nil), s.searchRes...), nil
}

func TestBookCatalogMapperPass0ISBNLookup(t *testing.T) {
	ol := &stubOpenLibrary{
		byISBN: map[string]openlibrary.Work{
			"9780441172719": {
				ID:               "OL893415W",
				Title:            "Dune",
				Authors:          []string{"Frank Herbert"},
				FirstPublishYear: 1965,
				ISBN13:           []string{"9780441172719", "9780593099322"},
				ISBN10:           []string{"0441172717"},
				Languages:        []string{"eng"},
				EditionCount:     120,
			},
		},
	}

	mapper := &BookCatalogMapper{
		OpenLibrary:     ol,
		AllowLiveLookup: true,
	}

	// ISBN-10 in filename converts canonically to ISBN-13 and matches Pass 0.
	res, err := mapper.Map(context.Background(), MapCandidate{
		Torrent: model.Torrent{
			Name: "Frank Herbert - Dune (ISBN 0-441-17271-7) [English].epub",
		},
		ContentType: model.ContentTypeEbook,
	})
	require.NoError(t, err)
	require.Equal(t, "isbn_openlibrary", res.Strategy)
	require.Equal(t, model.ContentTypeEbook, res.Content.Type)
	require.Equal(t, model.SourceOpenLibrary, res.Content.Source)
	require.Equal(t, "OL893415W", res.Content.ID)
	require.Equal(t, "Dune", res.Content.Title)
	require.Equal(t, model.Year(1965), res.Content.ReleaseYear)

	isbnVal, ok := res.Content.Identifier(model.SourceISBN)
	require.True(t, ok)
	require.Equal(t, "9780441172719", isbnVal)

	hasAuthor := false
	hasExtraISBN := false
	hasISBN10 := false
	for _, a := range res.Content.Attributes {
		if a.Key == "author" && a.Value == "Frank Herbert" {
			hasAuthor = true
		}
		if a.Source == model.SourceISBN && a.Key == "isbn_13:9780593099322" && a.Value == "9780593099322" {
			hasExtraISBN = true
		}
		if a.Source == model.SourceISBN && a.Key == "isbn_10" && a.Value == "0441172717" {
			hasISBN10 = true
		}
	}
	require.True(t, hasAuthor)
	require.True(t, hasExtraISBN)
	require.True(t, hasISBN10)

	// Second lookup hits TTL cache without calling OpenLibrary again.
	res2, err := mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Dune [9780441172719].epub"},
		ContentType: model.ContentTypeEbook,
	})
	require.NoError(t, err)
	require.Equal(t, "OL893415W", res2.Content.ID)
	require.Equal(t, int32(1), ol.isbnCalls.Load())
}

func TestBookCatalogMapperRespectsAllowLiveLookupFalse(t *testing.T) {
	ol := &stubOpenLibrary{
		byISBN: map[string]openlibrary.Work{
			"9780441172719": {ID: "OL893415W", Title: "Dune", Authors: []string{"Frank Herbert"}},
		},
	}
	mapper := &BookCatalogMapper{
		OpenLibrary:     ol,
		AllowLiveLookup: false,
	}

	_, err := mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Frank Herbert - Dune [9780441172719].epub"},
		ContentType: model.ContentTypeEbook,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)
	require.Zero(t, ol.isbnCalls.Load())
	require.Zero(t, ol.searchCalls.Load())
}

func TestBookCatalogMapperPrecisionAndAbstention(t *testing.T) {
	t.Run("exact title and author with subtitle and reprint year", func(t *testing.T) {
		ol := &stubOpenLibrary{
			searchRes: []openlibrary.Work{
				{
					ID:               "OL893415W",
					Title:            "Dune: A Novel",
					Authors:          []string{"Frank Herbert"},
					FirstPublishYear: 1965,
					EditionCount:     85,
				},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
		res, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "Herbert, Frank - Dune (2020) [EPUB]"},
			ContentType: model.ContentTypeEbook,
		})
		require.NoError(t, err)
		require.Equal(t, "OL893415W", res.Content.ID)
		require.Equal(t, "book_openlibrary", res.Strategy)
	})

	t.Run("short title without author abstains", func(t *testing.T) {
		ol := &stubOpenLibrary{
			searchRes: []openlibrary.Work{
				{ID: "OL893415W", Title: "Dune", Authors: []string{"Frank Herbert"}, EditionCount: 120},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
		_, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "Dune.epub"},
			ContentType: model.ContentTypeEbook,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched)
		require.Zero(t, ol.searchCalls.Load())
	})

	t.Run("conflicting author given name abstains", func(t *testing.T) {
		ol := &stubOpenLibrary{
			searchRes: []openlibrary.Work{
				{ID: "OL111W", Title: "Midnight Shadows", Authors: []string{"Jane Smith"}, EditionCount: 10},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
		_, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "John Smith - Midnight Shadows.epub"},
			ContentType: model.ContentTypeEbook,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched)
	})

	t.Run("sequel numeric mismatch abstains", func(t *testing.T) {
		ol := &stubOpenLibrary{
			searchRes: []openlibrary.Work{
				{ID: "OL893415W", Title: "Dune", Authors: []string{"Frank Herbert"}, EditionCount: 120},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
		_, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "Frank Herbert - Dune 2.epub"},
			ContentType: model.ContentTypeEbook,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched)
	})

	t.Run("impossible pre-publication year abstains", func(t *testing.T) {
		ol := &stubOpenLibrary{
			searchRes: []openlibrary.Work{
				{ID: "OL999W", Title: "Project Hail Mary", Authors: []string{"Andy Weir"}, FirstPublishYear: 2021, EditionCount: 25},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
		_, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "Andy Weir - Project Hail Mary (1998).epub"},
			ContentType: model.ContentTypeEbook,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched)
	})

	t.Run("bundle and anthology names abstain", func(t *testing.T) {
		ol := &stubOpenLibrary{
			searchRes: []openlibrary.Work{
				{ID: "OL1W", Title: "Stephen King Complete Collection", Authors: []string{"Stephen King"}, EditionCount: 10},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
		for _, name := range []string{
			"Stephen King - Complete Works Collection (EPUB)",
			"100 Best Sci-Fi Ebooks Pack [EPUB]",
			"Brandon Sanderson - Mistborn Trilogy Box Set.epub",
		} {
			_, err := mapper.Map(context.Background(), MapCandidate{
				Torrent:     model.Torrent{Name: name},
				ContentType: model.ContentTypeEbook,
			})
			require.ErrorIs(t, err, classification.ErrUnmatched, "name=%q", name)
		}
		require.Zero(t, ol.searchCalls.Load())
	})

	t.Run("ambiguous tied works without dominant margin abstain", func(t *testing.T) {
		ol := &stubOpenLibrary{
			searchRes: []openlibrary.Work{
				{ID: "OL100W", Title: "The Forgotten Garden", Authors: []string{"Alice Carter"}, EditionCount: 4},
				{ID: "OL200W", Title: "The Forgotten Garden", Authors: []string{"Alice Carter"}, EditionCount: 3},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
		_, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "Alice Carter - The Forgotten Garden.epub"},
			ContentType: model.ContentTypeEbook,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched)
	})

	t.Run("diacritics and author initials match cleanly", func(t *testing.T) {
		ol := &stubOpenLibrary{
			searchRes: []openlibrary.Work{
				{
					ID:               "OL27482W",
					Title:            "One Hundred Years of Solitude",
					Authors:          []string{"Gabriel García Márquez"},
					FirstPublishYear: 1967,
					EditionCount:     95,
				},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
		res, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "G. Garcia Marquez - One Hundred Years of Solitude.epub"},
			ContentType: model.ContentTypeEbook,
		})
		require.NoError(t, err)
		require.Equal(t, "OL27482W", res.Content.ID)
	})

	t.Run("pass0 abstains on bundles multi-book packs and sibling ISBN conflicts", func(t *testing.T) {
		ol := &stubOpenLibrary{
			byISBN: map[string]openlibrary.Work{
				"9780441172719": {ID: "OL893415W", Title: "Dune", Authors: []string{"Frank Herbert"}},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}

		// Bundle title with valid ISBN must abstain before Pass 0.
		_, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "Frank Herbert - Dune Trilogy Box Set [9780441172719].epub"},
			ContentType: model.ContentTypeEbook,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched)

		// Two distinct .epub files -> multi-book pack -> abstain.
		_, err = mapper.Map(context.Background(), MapCandidate{
			Torrent: model.Torrent{
				Name: "Frank Herbert - Dune [9780441172719]",
				Files: []model.TorrentFile{
					{Path: "Dune [9780441172719].epub", Size: 2_000_000},
					{Path: "Dune Messiah.epub", Size: 1_800_000},
				},
			},
			ContentType: model.ContentTypeEbook,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched)

		// Single-file torrent whose root Name ISBN conflicts with its file path ISBN -> abstain.
		_, err = mapper.Map(context.Background(), MapCandidate{
			Torrent: model.Torrent{
				Name: "Frank Herbert - Dune [9780441172719]",
				Files: []model.TorrentFile{
					{Path: "Other [9780804429573].epub", Size: 2_000_000},
				},
			},
			ContentType: model.ContentTypeEbook,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched)

		// Multi-format single book with conflicting ISBNs across sibling formats -> abstain.
		_, err = mapper.Map(context.Background(), MapCandidate{
			Torrent: model.Torrent{
				Name: "Frank Herbert - Dune [9780441172719]",
				Files: []model.TorrentFile{
					{Path: "Dune [9780441172719].epub", Size: 2_000_000},
					{Path: "Other [9780804429573].pdf", Size: 1_500_000},
				},
			},
			ContentType: model.ContentTypeEbook,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched)
		require.Zero(t, ol.isbnCalls.Load())

		// Multi-format single book (.epub + .mobi + .pdf) with no conflict succeeds.
		res, err := mapper.Map(context.Background(), MapCandidate{
			Torrent: model.Torrent{
				Name: "Frank Herbert - Dune [9780441172719]",
				Files: []model.TorrentFile{
					{Path: "Dune.epub", Size: 2_000_000},
					{Path: "Dune.mobi", Size: 1_900_000},
					{Path: "Dune.pdf", Size: 3_000_000},
				},
			},
			ContentType: model.ContentTypeEbook,
		})
		require.NoError(t, err)
		require.Equal(t, "OL893415W", res.Content.ID)
	})

	t.Run("pass1 does not poison canonical isbn with unverified torrent isbn", func(t *testing.T) {
		ol := &stubOpenLibrary{
			searchRes: []openlibrary.Work{
				{
					ID:               "OL893415W",
					Title:            "Dune",
					Authors:          []string{"Frank Herbert"},
					FirstPublishYear: 1965,
					ISBN13:           []string{"9780441172719"},
					EditionCount:     120,
				},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
		// Torrent has a checksum-valid ISBN (9780804429573) that misses Pass 0 and falls to Pass 1.
		res, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "Frank Herbert - Dune [ISBN 9780804429573].epub"},
			ContentType: model.ContentTypeEbook,
		})
		require.NoError(t, err)
		require.Equal(t, "book_openlibrary", res.Strategy)
		isbnID, ok := res.Content.Identifier(model.SourceISBN)
		require.True(t, ok)
		require.Equal(t, "9780441172719", isbnID, "Pass 1 must persist only catalog-verified ISBNs")
	})

	t.Run("subtitle sequel study guide and author near-collision abstentions", func(t *testing.T) {
		ol := &stubOpenLibrary{
			searchRes: []openlibrary.Work{
				{ID: "OL2W", Title: "Dune: Book 2", Authors: []string{"Frank Herbert"}, EditionCount: 30},
				{ID: "OL3W", Title: "Dune: Summary & Study Guide", Authors: []string{"Frank Herbert"}, EditionCount: 15},
				{ID: "OL4W", Title: "Dune: Complete Trilogy Box Set", Authors: []string{"Frank Herbert"}, EditionCount: 20},
			},
		}
		mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
		_, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "Frank Herbert - Dune.epub"},
			ContentType: model.ContentTypeEbook,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched)

		// Short given-name 1-edit collision, suffix hijack, and middle-name collision must all fail closed.
		require.Zero(t, matchBookAuthor(normalizeBookAuthor("John Smith"), []string{"Joan Smith"}))
		require.Zero(t, matchBookAuthor(normalizeBookAuthor("Mark Smith"), []string{"Mary Smith"}))
		require.Zero(t, matchBookAuthor(normalizeBookAuthor("John Smith Jr."), []string{"John Davis Jr."}))
		require.Zero(t, matchBookAuthor(normalizeBookAuthor("Dr. John Smith"), []string{"Dr. Jane Smith"}))
		require.Zero(t, matchBookAuthor(normalizeBookAuthor("John Thomas"), []string{"John Thomas Williams"}))
		require.Equal(t, 2, matchBookAuthor(normalizeBookAuthor("Dr. Frank Herbert Jr."), []string{"Herbert, Frank"}))
	})

	t.Run("mergeExistingBookContent preserves adult curation overview and primary isbn", func(t *testing.T) {
		existing := model.Content{
			Type:        model.ContentTypeEbook,
			Source:      model.SourceOpenLibrary,
			ID:          "OL893415W",
			Title:       "Dune",
			ReleaseYear: 1965,
			Adult:       model.NewNullBool(true),
			Overview:    model.NewNullString("Preserved overview"),
			CreatedAt:   time.Now().Add(-time.Hour),
			Attributes: []model.ContentAttribute{
				{ContentType: model.ContentTypeEbook, ContentSource: model.SourceOpenLibrary, ContentID: "OL893415W", Source: model.SourceISBN, Key: "id", Value: "9780441172719"},
			},
		}
		incoming := model.Content{
			Type:   model.ContentTypeEbook,
			Source: model.SourceOpenLibrary,
			ID:     "OL893415W",
			Title:  "Dune",
			Attributes: []model.ContentAttribute{
				{ContentType: model.ContentTypeEbook, ContentSource: model.SourceOpenLibrary, ContentID: "OL893415W", Source: model.SourceISBN, Key: "id", Value: "9780593099322"},
				{ContentType: model.ContentTypeEbook, ContentSource: model.SourceOpenLibrary, ContentID: "OL893415W", Source: model.SourceISBN, Key: "isbn_13:9780441172719", Value: "9780441172719"},
				{ContentType: model.ContentTypeEbook, ContentSource: model.SourceOpenLibrary, ContentID: "OL893415W", Source: model.SourceOpenLibrary, Key: "series", Value: "Dune Chronicles"},
			},
		}

		merged := mergeExistingBookContent(existing, incoming)
		require.True(t, merged.Adult.Valid && merged.Adult.Bool, "Adult=true must never be wiped")
		require.Equal(t, "Preserved overview", merged.Overview.String)
		primaryISBN, ok := merged.Identifier(model.SourceISBN)
		require.True(t, ok)
		require.Equal(t, "9780441172719", primaryISBN)

		keys := map[string]string{}
		for _, a := range merged.Attributes {
			keys[a.Source+":"+a.Key] = a.Value
		}
		require.Equal(t, "9780593099322", keys["isbn:isbn_13:9780593099322"])
		require.NotContains(t, keys, "isbn:isbn_13:9780441172719")
		require.Equal(t, "Dune Chronicles", keys["openlibrary:series"])
	})
}

func TestBookCatalogMapperSingleflightCancellationIsolation(t *testing.T) {
	ol := &stubOpenLibrary{
		delay: 40 * time.Millisecond,
		byISBN: map[string]openlibrary.Work{
			"9780441172719": {ID: "OL893415W", Title: "Dune", Authors: []string{"Frank Herbert"}},
		},
	}
	mapper := &BookCatalogMapper{OpenLibrary: ol, AllowLiveLookup: true}
	cand := MapCandidate{
		Torrent:     model.Torrent{Name: "Frank Herbert - Dune [9780441172719].epub"},
		ContentType: model.ContentTypeEbook,
	}

	ctxCancel, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()

	var wg sync.WaitGroup
	var errA, errB error
	var resB MappedResult

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errA = mapper.Map(ctxCancel, cand)
	}()
	go func() {
		defer wg.Done()
		time.Sleep(2 * time.Millisecond)
		resB, errB = mapper.Map(context.Background(), cand)
	}()
	wg.Wait()

	require.ErrorIs(t, errA, context.DeadlineExceeded)
	require.NoError(t, errB)
	require.Equal(t, "OL893415W", resB.Content.ID)
	require.Equal(t, int32(1), ol.isbnCalls.Load())
}
