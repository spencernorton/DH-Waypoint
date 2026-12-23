package admission

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/openlibrary"
	"github.com/spencernorton/DH-Waypoint/internal/titlenorm"
	"golang.org/x/text/unicode/norm"
)

// BookCatalogIndex abstracts an optional local/offline canonical book index
// (such as a prebuilt Open Library SQLite/FTS5 index) consulted before live
// HTTP lookups.
type BookCatalogIndex interface {
	LookupByISBN(ctx context.Context, isbn string) (openlibrary.Work, error)
	Search(ctx context.Context, title, author string, year int) ([]openlibrary.Work, error)
}

// BookCatalogMapper resolves Stage 2 ebook candidates to canonical Open Library
// (or optional Hardcover) work records with high-precision abstention:
//   - Bundle / multi-book pack & sibling-ISBN conflict gate before Pass 0.
//   - Pass 0: Exact checksum-verified ISBN-13 / ISBN-10 lookup (Local PG ->
//     optional OfflineIndex -> OpenLibrary -> optional Hardcover).
//   - Pass 1: High-precision Title + Author matching with surname confirmation,
//     volume/numeric parity, companion/pack rejection, short-title guard, year
//     consistency, and runner-up margin abstention.
//
// Ambiguous, bundle/anthology, or unverified titles fail closed with
// classification.ErrUnmatched so unmapped releases never false-attach.
type BookCatalogMapper struct {
	Local           classifier.LocalSearch
	OfflineIndex    BookCatalogIndex
	OpenLibrary     openlibrary.Client
	Hardcover       BookCatalogIndex
	AllowLiveLookup bool

	cacheMu   sync.Mutex
	cache     map[string]cachedMapEntry
	inflight  map[string]*inflightMapCall
	cacheHits int64
}

var (
	bookPackTitleRe      = regexp.MustCompile(`(?i)\b(?:collection|anthology|omnibus|box[\s._-]*set|complete[\s._-]+(?:works|series|novels|books|collection)|trilogy|tetralogy|duology|pack|bundle|calibre[\s._-]+library|ebooks?[\s._-]+pack|\d{2,}\s*(?:books?|ebooks?|novels?))\b`)
	bookCompanionTitleRe = regexp.MustCompile(`(?i)\b(?:summary|study[\s._-]+guide|workbook|companion|cliff[\s._-]*notes|cliffsnotes|sparknotes|graphic[\s._-]+novel|coloring[\s._-]+book|trivia|quiz|analysis[\s._-]+of|reader'?s[\s._-]+guide)\b`)
	bookNumberRe         = regexp.MustCompile(`(?i)\b(?:\d{1,4}|(?:i{2,3}|iv|vi{1,3}|ix|xi{1,3}))\b`)
	bookSpacesRe         = regexp.MustCompile(`\s+`)

	bookAuthorAffixes = map[string]bool{
		"dr": true, "mr": true, "mrs": true, "ms": true, "miss": true,
		"prof": true, "professor": true, "sir": true, "dame": true, "rev": true,
		"jr": true, "sr": true, "ii": true, "iii": true, "iv": true,
		"phd": true, "md": true, "esq": true,
	}
	bookFileExtSet = map[string]bool{
		"epub": true, "azw3": true, "mobi": true, "pdf": true,
	}
)

// Map resolves an ebook MapCandidate to a canonical model.Content row.
func (m *BookCatalogMapper) Map(ctx context.Context, cand MapCandidate) (MappedResult, error) {
	if cand.ContentType != model.ContentTypeEbook {
		return MappedResult{}, classification.ErrUnmatched
	}

	info := parsers.ParseEbook(cand.Torrent.Name, cand.Torrent.Files)
	// Fallback to processor-extracted title/year only when deterministic parser
	// could not recover a title.
	if info.Title == "" && cand.ProcessorResult.Proposal != nil && cand.ProcessorResult.Proposal.Extraction != nil {
		if extTitle := strings.TrimSpace(cand.ProcessorResult.Proposal.Extraction.Title); extTitle != "" {
			info.Title = extTitle
		}
		if info.Year.IsNil() && cand.ProcessorResult.Proposal.Extraction.Year >= 1800 && cand.ProcessorResult.Proposal.Extraction.Year <= 2100 {
			info.Year = model.Year(cand.ProcessorResult.Proposal.Extraction.Year)
		}
	}

	// Gate both Pass 0 and Pass 1 against bundles, box sets, anthologies,
	// multi-book packs (2+ files of the same ebook format), and sibling ISBN conflicts.
	if isBookBundleOrGeneric(info.Title, cand.Torrent.Name) || hasConflictingOrMultiBookFiles(cand.Torrent.Files, info.ISBN13) {
		return MappedResult{}, classification.ErrUnmatched
	}

	attrs := buildEbookAttributes(info)

	// Pass 0: Exact checksum-verified ISBN lookup.
	if info.ISBN13 != "" {
		cacheKey := "isbn:" + info.ISBN13
		content, strategy, err := m.lookupCached(ctx, cacheKey, func(callCtx context.Context) (model.Content, string, error) {
			return m.resolveByISBN(callCtx, info)
		})
		if err == nil && content.ID != "" {
			attrs.BaseTitle = model.NewNullString(content.Title)
			return MappedResult{
				Content:    content,
				Attributes: attrs,
				Strategy:   strategy,
			}, nil
		}
		if err != nil && !errors.Is(err, classification.ErrUnmatched) {
			return MappedResult{}, err
		}
	}

	// Pass 1: High-precision Title + Author matching with strict abstention.
	queryTitle := strings.TrimSpace(info.Title)
	if queryTitle == "" {
		return MappedResult{}, classification.ErrUnmatched
	}

	normTitle := normalizeBookTitle(queryTitle)
	normAuthor := normalizeBookAuthor(info.Author)
	if normTitle == "" {
		return MappedResult{}, classification.ErrUnmatched
	}

	// Short titles ("It", "Dune", "1984") require author confirmation.
	if normAuthor == "" && !canMatchTitleWithoutAuthor(normTitle) {
		return MappedResult{}, classification.ErrUnmatched
	}

	cacheKey := "book:" + normTitle + "|" + normAuthor + "|" + strconv.Itoa(int(info.Year))
	content, strategy, err := m.lookupCached(ctx, cacheKey, func(callCtx context.Context) (model.Content, string, error) {
		return m.resolveByTitleAuthor(callCtx, info)
	})
	if err != nil {
		return MappedResult{}, err
	}
	if content.ID == "" {
		return MappedResult{}, classification.ErrUnmatched
	}

	attrs.BaseTitle = model.NewNullString(content.Title)
	return MappedResult{
		Content:    content,
		Attributes: attrs,
		Strategy:   strategy,
	}, nil
}

// hasConflictingOrMultiBookFiles detects multi-book packs (2+ book files sharing
// the same ebook extension, while permitting multi-format editions of one book
// such as Dune.epub + Dune.mobi + Dune.pdf) and sibling files carrying distinct
// ISBN-13 identifiers.
func hasConflictingOrMultiBookFiles(files []model.TorrentFile, primaryISBN13 string) bool {
	if len(files) == 0 {
		return false
	}
	extCounts := make(map[string]int, 4)
	seenISBN := primaryISBN13
	for _, f := range files {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(f.Path)), ".")
		if !bookFileExtSet[ext] {
			continue
		}
		extCounts[ext]++
		if extCounts[ext] >= 2 {
			return true
		}
		if i13, _ := parsers.ExtractISBNs(f.Path); i13 != "" {
			if seenISBN != "" && seenISBN != i13 {
				return true
			}
			seenISBN = i13
		}
	}
	return false
}

func buildEbookAttributes(info parsers.EbookInfo) classification.ContentAttributes {
	attrs := classification.ContentAttributes{
		ContentType: model.NewNullContentType(model.ContentTypeEbook),
	}
	if info.Title != "" {
		attrs.BaseTitle = model.NewNullString(info.Title)
	}
	if !info.Year.IsNil() {
		attrs.Date = model.Date{Year: info.Year}
	}
	if info.Language.Valid {
		attrs.Languages = model.Languages{info.Language.Language: {}}
	}
	return attrs
}

func (m *BookCatalogMapper) resolveByISBN(ctx context.Context, info parsers.EbookInfo) (model.Content, string, error) {
	// 1. Local PostgreSQL content_attributes (source='isbn', value=isbn13/isbn10).
	if m.Local != nil {
		if c, err := m.Local.ContentByID(ctx, model.ContentRef{
			Type:   model.ContentTypeEbook,
			Source: model.SourceISBN,
			ID:     info.ISBN13,
		}); err == nil && c.ID != "" {
			return c, "isbn_local", nil
		} else if err != nil && !errors.Is(err, classification.ErrUnmatched) {
			return model.Content{}, "", err
		}
		if info.ISBN10 != "" {
			if c, err := m.Local.ContentByID(ctx, model.ContentRef{
				Type:   model.ContentTypeEbook,
				Source: model.SourceISBN,
				ID:     info.ISBN10,
			}); err == nil && c.ID != "" {
				return c, "isbn_local", nil
			} else if err != nil && !errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
		}
	}

	// 2. Optional offline Open Library index.
	if m.OfflineIndex != nil {
		work, err := m.lookupWorkByISBN(ctx, m.OfflineIndex, info)
		if err == nil && work.ID != "" {
			return m.workToContent(ctx, model.SourceOpenLibrary, work, info, true), "isbn_offline", nil
		}
		if err != nil && !errors.Is(err, openlibrary.ErrNotFound) && !errors.Is(err, classification.ErrUnmatched) {
			return model.Content{}, "", err
		}
	}

	// 3. Live Open Library lookup (opt-in).
	if m.AllowLiveLookup && m.OpenLibrary != nil {
		work, err := m.lookupWorkByISBN(ctx, m.OpenLibrary, info)
		if err == nil && work.ID != "" {
			return m.workToContent(ctx, model.SourceOpenLibrary, work, info, true), "isbn_openlibrary", nil
		}
		if err != nil && !errors.Is(err, openlibrary.ErrNotFound) && !errors.Is(err, classification.ErrUnmatched) {
			return model.Content{}, "", err
		}
	}

	// 4. Optional Hardcover fallback.
	if m.AllowLiveLookup && m.Hardcover != nil {
		work, err := m.lookupWorkByISBN(ctx, m.Hardcover, info)
		if err == nil && work.ID != "" {
			return m.workToContent(ctx, model.SourceHardcover, work, info, true), "isbn_hardcover", nil
		}
		if err != nil && !errors.Is(err, openlibrary.ErrNotFound) && !errors.Is(err, classification.ErrUnmatched) {
			return model.Content{}, "", err
		}
	}

	return model.Content{}, "", classification.ErrUnmatched
}

func (m *BookCatalogMapper) lookupWorkByISBN(ctx context.Context, src openlibrary.Client, info parsers.EbookInfo) (openlibrary.Work, error) {
	work, err := src.LookupByISBN(ctx, info.ISBN13)
	if err == nil && work.ID != "" {
		return work, nil
	}
	if err != nil && !errors.Is(err, openlibrary.ErrNotFound) && !errors.Is(err, classification.ErrUnmatched) {
		return openlibrary.Work{}, err
	}
	if info.ISBN10 != "" {
		return src.LookupByISBN(ctx, info.ISBN10)
	}
	return openlibrary.Work{}, openlibrary.ErrNotFound
}

func (m *BookCatalogMapper) resolveByTitleAuthor(ctx context.Context, info parsers.EbookInfo) (model.Content, string, error) {
	// 1. Local PG candidates first (pass year=0 so dated ebook reprints still
	//    retrieve the canonical first-edition work; selectBestBookWork enforces
	//    reprint year consistency).
	if m.Local != nil {
		candidates, err := m.Local.ContentCandidatesBySearch(ctx, model.ContentTypeEbook, info.Title, 0, 15)
		if err != nil {
			return model.Content{}, "", err
		}
		if len(candidates) > 0 {
			works := make([]openlibrary.Work, 0, len(candidates))
			byKey := make(map[string]model.Content, len(candidates))
			for _, c := range candidates {
				if c.ID == "" || c.Type != model.ContentTypeEbook {
					continue
				}
				key := c.Source + ":" + c.ID
				byKey[key] = c
				works = append(works, contentToWork(c, key))
			}
			if best, ok := selectBestBookWork(works, info, true); ok {
				if c, found := byKey[best.ID]; found {
					return c, "book_local", nil
				}
			}
		}
	}

	// 2. Optional offline Open Library index (trustTorrentISBN=false on Pass 1).
	if m.OfflineIndex != nil {
		works, err := m.OfflineIndex.Search(ctx, info.Title, info.Author, int(info.Year))
		if err != nil {
			return model.Content{}, "", err
		}
		if best, ok := selectBestBookWork(works, info, false); ok {
			return m.workToContent(ctx, model.SourceOpenLibrary, best, info, false), "book_offline", nil
		}
	}

	// 3. Opt-in live Open Library search.
	if m.AllowLiveLookup && m.OpenLibrary != nil {
		works, err := m.OpenLibrary.Search(ctx, info.Title, info.Author, int(info.Year))
		if err != nil {
			return model.Content{}, "", err
		}
		if best, ok := selectBestBookWork(works, info, false); ok {
			return m.workToContent(ctx, model.SourceOpenLibrary, best, info, false), "book_openlibrary", nil
		}
	}

	// 4. Optional Hardcover fallback.
	if m.AllowLiveLookup && m.Hardcover != nil {
		works, err := m.Hardcover.Search(ctx, info.Title, info.Author, int(info.Year))
		if err != nil {
			return model.Content{}, "", err
		}
		if best, ok := selectBestBookWork(works, info, false); ok {
			return m.workToContent(ctx, model.SourceHardcover, best, info, false), "book_hardcover", nil
		}
	}

	return model.Content{}, "", classification.ErrUnmatched
}

type scoredBookCandidate struct {
	work         openlibrary.Work
	titleDist    int
	exactFull    bool
	authorScore  int // 2 = full/initial+surname match, 1 = surname match, 0 = no author query
	editionCount int
	yearPenalty  int
}

func selectBestBookWork(works []openlibrary.Work, info parsers.EbookInfo, localCatalog bool) (openlibrary.Work, bool) {
	queryNorm := normalizeBookTitle(info.Title)
	if queryNorm == "" {
		return openlibrary.Work{}, false
	}
	queryNums := extractBookNumbers(queryNorm)
	queryHasCompanion := bookCompanionTitleRe.MatchString(info.Title)
	queryAuthor := normalizeBookAuthor(info.Author)
	requireAuthor := queryAuthor != ""
	if !requireAuthor && !canMatchTitleWithoutAuthor(queryNorm) {
		return openlibrary.Work{}, false
	}

	// Deduplicate by work ID before scoring.
	seen := make(map[string]struct{}, len(works))
	scored := make([]scoredBookCandidate, 0, len(works))

	for _, w := range works {
		if w.ID == "" || strings.TrimSpace(w.Title) == "" {
			continue
		}
		if _, dup := seen[w.ID]; dup {
			continue
		}
		seen[w.ID] = struct{}{}

		// Reject candidate bundles/box-sets and unrequested study guides/summaries.
		if bookPackTitleRe.MatchString(w.Title) {
			continue
		}
		if !queryHasCompanion && bookCompanionTitleRe.MatchString(w.Title) {
			continue
		}

		// Reject impossible year combinations: an ebook edition cannot predate
		// the work's first publication by more than 2 years.
		yearPenalty := 0
		if !info.Year.IsNil() && w.FirstPublishYear >= 1800 && w.FirstPublishYear <= 2100 {
			if int(info.Year) < w.FirstPublishYear-2 {
				continue
			}
			diff := int(info.Year) - w.FirstPublishYear
			if diff < 0 {
				diff = -diff
			}
			if diff > 1 {
				yearPenalty = 1
			}
		}

		// Author confirmation: required whenever query carries an author.
		authorScore := 0
		if requireAuthor {
			authorScore = matchBookAuthor(queryAuthor, w.Authors)
			if authorScore == 0 {
				continue
			}
		}

		// Title comparison (full normalized title or main title before ':' subtitle).
		candFull := normalizeBookTitle(w.Title)
		candMain := candFull
		if colon := strings.IndexByte(w.Title, ':'); colon > 0 {
			if mainPart := normalizeBookTitle(w.Title[:colon]); mainPart != "" {
				candMain = mainPart
			}
		}

		// Volume / sequel numeric parity across the FULL candidate title so
		// subtitles like "Dune: Book 2" never match numberless "Dune".
		dist, exactFull, ok := compareBookTitles(queryNorm, queryNums, candFull, candMain, requireAuthor)
		if !ok {
			continue
		}

		// Without author confirmation, enforce strict full exact title match and
		// established work prominence (unless matching a previously vetted local work).
		if !requireAuthor {
			if dist != 0 || !exactFull {
				continue
			}
			if !localCatalog && w.EditionCount < 3 {
				continue
			}
		}

		scored = append(scored, scoredBookCandidate{
			work:         w,
			titleDist:    dist,
			exactFull:    exactFull,
			authorScore:  authorScore,
			editionCount: w.EditionCount,
			yearPenalty:  yearPenalty,
		})
	}

	if len(scored) == 0 {
		return openlibrary.Work{}, false
	}

	sort.SliceStable(scored, func(i, j int) bool {
		a, b := scored[i], scored[j]
		if a.titleDist != b.titleDist {
			return a.titleDist < b.titleDist
		}
		if a.exactFull != b.exactFull {
			return a.exactFull
		}
		if a.authorScore != b.authorScore {
			return a.authorScore > b.authorScore
		}
		if a.yearPenalty != b.yearPenalty {
			return a.yearPenalty < b.yearPenalty
		}
		return a.editionCount > b.editionCount
	})

	top := scored[0]
	if len(scored) == 1 {
		return top.work, true
	}

	runner := scored[1]
	// Clear separation on title distance or full-title exactness.
	if top.titleDist < runner.titleDist {
		return top.work, true
	}
	if top.exactFull && !runner.exactFull {
		return top.work, true
	}
	if top.authorScore > runner.authorScore {
		return top.work, true
	}
	// When no author was provided, never guess between two works sharing the same title.
	if !requireAuthor {
		return openlibrary.Work{}, false
	}
	// With matching author & equal title score, only allow a clear canonical work
	// that strongly dominates edition count (>= 3x runner-up and >= 3 editions).
	if top.editionCount >= 3 && top.editionCount >= runner.editionCount*3 {
		return top.work, true
	}
	return openlibrary.Work{}, false
}

func compareBookTitles(queryNorm string, queryNums []string, candFull, candMain string, hasAuthor bool) (dist int, exactFull bool, ok bool) {
	candFullNums := extractBookNumbers(candFull)
	if !slices.Equal(queryNums, candFullNums) {
		return 0, false, false
	}
	if queryNorm == candFull {
		return 0, true, true
	}
	if hasAuthor && candMain != candFull && queryNorm == candMain {
		return 0, false, true
	}
	if hasAuthor && len(queryNorm) >= 8 {
		if d := boundedLevenshtein(queryNorm, candFull, 1); d >= 0 {
			return d, true, true
		}
		if candMain != candFull {
			if d := boundedLevenshtein(queryNorm, candMain, 1); d >= 0 {
				return d, false, true
			}
		}
	}
	return 0, false, false
}

func matchBookAuthor(queryAuthor string, workAuthors []string) int {
	qTokens := strings.Fields(queryAuthor)
	if len(qTokens) == 0 || len(workAuthors) == 0 {
		return 0
	}
	qSurname := qTokens[len(qTokens)-1]
	if len(qSurname) < 2 {
		return 0
	}
	qGiven := ""
	if len(qTokens) >= 2 {
		qGiven = qTokens[0]
	}

	best := 0
	for _, raw := range workAuthors {
		wNorm := normalizeBookAuthor(invertCommaAuthor(raw))
		wTokens := strings.Fields(wNorm)
		if len(wTokens) == 0 {
			continue
		}
		wSurname := wTokens[len(wTokens)-1]
		if wSurname != qSurname {
			continue
		}
		// Single-token author query (surname only) matches surname directly.
		if qGiven == "" {
			if best < 1 {
				best = 1
			}
			continue
		}
		// Multi-token author query: verify given name / initial agreement when
		// candidate also has a given name so "John Smith" never matches "Jane Smith"
		// or "Joan Smith".
		if len(wTokens) >= 2 {
			wGiven := wTokens[0]
			switch {
			case wGiven == qGiven:
				return 2
			case len(qGiven) == 1 && strings.HasPrefix(wGiven, qGiven):
				if best < 2 {
					best = 2
				}
			case len(wGiven) == 1 && strings.HasPrefix(qGiven, wGiven):
				if best < 2 {
					best = 2
				}
			case len(wGiven) >= 7 && len(qGiven) >= 7 && wGiven[0] == qGiven[0] && boundedLevenshtein(wGiven, qGiven, 1) >= 0:
				if best < 2 {
					best = 2
				}
			case slices.Contains(wTokens[:len(wTokens)-1], qGiven):
				if best < 2 {
					best = 2
				}
			default:
				// Explicit conflicting given name -> reject this work author.
				continue
			}
		} else if best < 1 {
			best = 1
		}
	}
	return best
}

func invertCommaAuthor(raw string) string {
	parts := strings.Split(raw, ",")
	if len(parts) != 2 {
		return raw
	}
	last := strings.Fields(strings.TrimSpace(parts[0]))
	first := strings.Fields(strings.TrimSpace(parts[1]))
	if len(last) >= 1 && len(last) <= 2 && len(first) >= 1 && len(first) <= 3 {
		return strings.TrimSpace(parts[1]) + " " + strings.TrimSpace(parts[0])
	}
	return raw
}

func (m *BookCatalogMapper) workToContent(
	ctx context.Context,
	source string,
	work openlibrary.Work,
	info parsers.EbookInfo,
	trustTorrentISBN bool,
) model.Content {
	content := model.Content{
		Type:   model.ContentTypeEbook,
		Source: source,
		ID:     strings.TrimSpace(work.ID),
		Title:  strings.TrimSpace(work.Title),
	}
	if work.FirstPublishYear >= 1800 && work.FirstPublishYear <= 2100 {
		content.ReleaseYear = model.Year(work.FirstPublishYear)
	}
	if lang := parseOpenLibraryLanguage(work.Languages); lang.Valid {
		content.OriginalLanguage = lang
	}

	attrs := make([]model.ContentAttribute, 0, 8)
	addedKeys := make(map[string]struct{}, 8)
	addAttr := func(attrSrc, key, val string) {
		val = strings.TrimSpace(val)
		if val == "" || attrSrc == "" || key == "" {
			return
		}
		pk := attrSrc + "\x00" + key
		if _, dup := addedKeys[pk]; dup {
			return
		}
		addedKeys[pk] = struct{}{}
		attrs = append(attrs, model.ContentAttribute{
			ContentType:   model.ContentTypeEbook,
			ContentSource: source,
			ContentID:     content.ID,
			Source:        attrSrc,
			Key:           key,
			Value:         val,
		})
	}

	primaryAuthor := ""
	for _, a := range work.Authors {
		if trimmed := strings.TrimSpace(a); trimmed != "" {
			primaryAuthor = trimmed
			break
		}
	}
	if primaryAuthor == "" {
		primaryAuthor = strings.TrimSpace(info.Author)
	}
	if primaryAuthor != "" {
		addAttr(source, "author", primaryAuthor)
	}
	if info.Series != "" {
		addAttr(source, "series", info.Series)
	}

	// Collect deduplicated checksum-verified ISBN-13s and ISBN-10s.
	// Only trust the torrent's own ISBN on Pass-0 ISBN resolutions so Pass-1
	// Title+Author matches can never poison canonical key='id' with an unverified ISBN.
	var isbn13s []string
	var primaryISBN10 string
	addISBN := func(raw string) {
		i13, i10 := parsers.ParseISBN(raw)
		if i13 == "" {
			return
		}
		if !slices.Contains(isbn13s, i13) {
			isbn13s = append(isbn13s, i13)
		}
		if primaryISBN10 == "" && i10 != "" {
			primaryISBN10 = i10
		}
	}
	if trustTorrentISBN && info.ISBN13 != "" {
		addISBN(info.ISBN13)
	}
	for _, s := range work.ISBN13 {
		addISBN(s)
		if len(isbn13s) >= 4 {
			break
		}
	}
	for _, s := range work.ISBN10 {
		addISBN(s)
		if len(isbn13s) >= 4 {
			break
		}
	}

	if len(isbn13s) > 0 {
		// Primary ISBN-13 stored under key='id' powers Content.Identifier("isbn"),
		// TorrentContentIdentifiersCriteria, content_attributes_isbn_lookup_idx,
		// and DH-TMS sync.
		addAttr(model.SourceISBN, "id", isbn13s[0])
		for _, extra := range isbn13s[1:] {
			addAttr(model.SourceISBN, "isbn_13:"+extra, extra)
		}
	}
	if primaryISBN10 != "" {
		addAttr(model.SourceISBN, "isbn_10", primaryISBN10)
	}

	content.Attributes = attrs
	// If this canonical work is already stored locally, preserve all curated
	// and canonical fields (Adult, Overview, OriginalTitle, VoteCount, prior
	// Attributes) and only merge genuinely new attributes without clobbering
	// existing primary ISBN or adult curation flags.
	if m.Local != nil {
		if existing, err := m.Local.ContentByID(ctx, model.ContentRef{
			Type:   model.ContentTypeEbook,
			Source: source,
			ID:     content.ID,
		}); err == nil && existing.ID != "" {
			return mergeExistingBookContent(existing, content)
		}
	}

	return content
}

func mergeExistingBookContent(existing, incoming model.Content) model.Content {
	existingAttrMap := make(map[string]model.ContentAttribute, len(existing.Attributes))
	for _, ea := range existing.Attributes {
		existingAttrMap[ea.Source+"\x00"+ea.Key] = ea
	}
	existingISBN, hasExistingISBN := existing.Identifier(model.SourceISBN)

	mergedAttrs := make([]model.ContentAttribute, 0, len(existing.Attributes)+len(incoming.Attributes))
	seenPK := make(map[string]struct{}, len(existing.Attributes)+len(incoming.Attributes))
	for _, ea := range existing.Attributes {
		pk := ea.Source + "\x00" + ea.Key
		if _, dup := seenPK[pk]; dup {
			continue
		}
		seenPK[pk] = struct{}{}
		mergedAttrs = append(mergedAttrs, ea)
	}

	hasNew := false
	for _, na := range incoming.Attributes {
		attr := na
		// Never clobber an existing primary key='id' ISBN; store any distinct
		// new edition ISBN as key='isbn_13:<val>' and skip redundant duplicates.
		if attr.Source == model.SourceISBN && attr.Key == "id" && hasExistingISBN && existingISBN != "" {
			if attr.Value == existingISBN {
				continue
			}
			attr.Key = "isbn_13:" + attr.Value
		}
		if attr.Source == model.SourceISBN && strings.HasPrefix(attr.Key, "isbn_13:") && hasExistingISBN && attr.Value == existingISBN {
			continue
		}
		pk := attr.Source + "\x00" + attr.Key
		if prev, ok := existingAttrMap[pk]; ok && prev.Value == attr.Value {
			continue
		}
		if _, dup := seenPK[pk]; dup {
			continue
		}
		seenPK[pk] = struct{}{}
		mergedAttrs = append(mergedAttrs, attr)
		hasNew = true
	}

	if !hasNew {
		return existing
	}

	merged := existing
	if merged.Title == "" {
		merged.Title = incoming.Title
	}
	if merged.ReleaseYear.IsNil() && !incoming.ReleaseYear.IsNil() {
		merged.ReleaseYear = incoming.ReleaseYear
	}
	if !merged.OriginalLanguage.Valid && incoming.OriginalLanguage.Valid {
		merged.OriginalLanguage = incoming.OriginalLanguage
	}
	merged.Attributes = mergedAttrs
	// Zero CreatedAt solely so Stage 3 commit_pg upserts the merged attributes
	// and refreshed TSV (while preserving existing Adult, Overview, OriginalTitle,
	// and DB created_at via DoUpdates).
	merged.CreatedAt = time.Time{}
	return merged
}

func contentToWork(c model.Content, syntheticID string) openlibrary.Work {
	w := openlibrary.Work{
		ID:               syntheticID,
		Title:            c.Title,
		FirstPublishYear: int(c.ReleaseYear),
		EditionCount:     5, // already vetted canonical local record
	}
	for _, a := range c.Attributes {
		if a.Key == "author" && strings.TrimSpace(a.Value) != "" {
			w.Authors = append(w.Authors, strings.TrimSpace(a.Value))
		}
	}
	return w
}

func (m *BookCatalogMapper) lookupCached(
	ctx context.Context,
	key string,
	fn func(context.Context) (model.Content, string, error),
) (model.Content, string, error) {
	if err := ctx.Err(); err != nil {
		return model.Content{}, "", err
	}
	now := time.Now()
	m.cacheMu.Lock()
	if m.cache != nil {
		if ent, ok := m.cache[key]; ok {
			if now.Before(ent.expiresAt) {
				m.cacheHits++
				m.cacheMu.Unlock()
				return ent.content, ent.strategy, ent.err
			}
			delete(m.cache, key)
		}
	}
	if m.inflight != nil {
		if call, ok := m.inflight[key]; ok {
			m.cacheMu.Unlock()
			select {
			case <-call.done:
				return call.content, call.strategy, call.err
			case <-ctx.Done():
				return model.Content{}, "", ctx.Err()
			}
		}
	}
	if m.inflight == nil {
		m.inflight = make(map[string]*inflightMapCall)
	}
	call := &inflightMapCall{done: make(chan struct{})}
	m.inflight[key] = call
	m.cacheMu.Unlock()

	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mapSingleflightTimeout)
	go func() {
		defer cancel()
		content, strategy, err := fn(callCtx)
		call.content, call.strategy, call.err = content, strategy, err

		m.cacheMu.Lock()
		delete(m.inflight, key)
		if err == nil || errors.Is(err, classification.ErrUnmatched) {
			if m.cache == nil {
				m.cache = make(map[string]cachedMapEntry, 256)
			}
			if len(m.cache) >= mapCacheMaxEntries {
				evictNow := time.Now()
				for k, ent := range m.cache {
					if !evictNow.Before(ent.expiresAt) {
						delete(m.cache, k)
					}
				}
				if len(m.cache) >= mapCacheMaxEntries {
					clear(m.cache)
				}
			}
			ttl := mapCacheHitTTL
			if err != nil {
				ttl = mapCacheMissTTL
			}
			m.cache[key] = cachedMapEntry{
				content:   content,
				strategy:  strategy,
				err:       err,
				expiresAt: time.Now().Add(ttl),
			}
		}
		close(call.done)
		m.cacheMu.Unlock()
	}()

	select {
	case <-call.done:
		return call.content, call.strategy, call.err
	case <-ctx.Done():
		return model.Content{}, "", ctx.Err()
	}
}

func isBookBundleOrGeneric(title, rawName string) bool {
	if bookPackTitleRe.MatchString(title) || bookPackTitleRe.MatchString(rawName) {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(title))
	switch lower {
	case "ebook", "ebooks", "book", "books", "epub", "pdf", "mobi", "azw3", "novel", "novels", "untitled", "unknown":
		return true
	}
	return false
}

func canMatchTitleWithoutAuthor(normTitle string) bool {
	words := strings.Fields(normTitle)
	if len(words) < 2 {
		return false
	}
	alnum := 0
	for _, r := range normTitle {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			alnum++
		}
	}
	return alnum >= 10
}

func normalizeBookTitle(raw string) string {
	s := stripDiacritics(raw)
	s = strings.ReplaceAll(s, "&", " and ")
	s = titlenorm.NormalizeTitleForMatch(s)
	return strings.TrimSpace(bookSpacesRe.ReplaceAllString(s, " "))
}

func normalizeBookAuthor(raw string) string {
	s := stripDiacritics(strings.ToLower(strings.TrimSpace(raw)))
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			sb.WriteRune(r)
		case r == '\'' || r == '\u2019':
			continue
		default:
			sb.WriteByte(' ')
		}
	}
	fields := strings.Fields(sb.String())
	filtered := make([]string, 0, len(fields))
	for _, f := range fields {
		if bookAuthorAffixes[f] {
			continue
		}
		filtered = append(filtered, f)
	}
	return strings.Join(filtered, " ")
}

func stripDiacritics(s string) string {
	decomposed := norm.NFD.String(s)
	var sb strings.Builder
	sb.Grow(len(decomposed))
	for _, r := range decomposed {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

func extractBookNumbers(normTitle string) []string {
	matches := bookNumberRe.FindAllString(strings.ToLower(normTitle), -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if n, err := strconv.Atoi(m); err == nil {
			out = append(out, strconv.Itoa(n))
		} else {
			out = append(out, romanToArabic(m))
		}
	}
	return out
}

func romanToArabic(r string) string {
	switch strings.ToLower(r) {
	case "ii":
		return "2"
	case "iii":
		return "3"
	case "iv":
		return "4"
	case "vi":
		return "6"
	case "vii":
		return "7"
	case "viii":
		return "8"
	case "ix":
		return "9"
	case "xi":
		return "11"
	case "xii":
		return "12"
	case "xiii":
		return "13"
	default:
		return r
	}
}

func boundedLevenshtein(a, b string, maxDist int) int {
	ra := []rune(a)
	rb := []rune(b)
	la, lb := len(ra), len(rb)
	diff := la - lb
	if diff < 0 {
		diff = -diff
	}
	if diff > maxDist {
		return -1
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		rowMin := curr[0]
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			v := min(prev[j]+1, curr[j-1]+1, prev[j-1]+cost)
			curr[j] = v
			if v < rowMin {
				rowMin = v
			}
		}
		if rowMin > maxDist {
			return -1
		}
		prev, curr = curr, prev
	}
	if prev[lb] > maxDist {
		return -1
	}
	return prev[lb]
}

var openLibraryLangMap = map[string]string{
	"eng": "en", "en": "en",
	"fre": "fr", "fra": "fr", "fr": "fr",
	"ger": "de", "deu": "de", "de": "de",
	"spa": "es", "es": "es",
	"ita": "it", "it": "it",
	"por": "pt", "pt": "pt",
	"rus": "ru", "ru": "ru",
	"jpn": "ja", "ja": "ja",
	"kor": "ko", "ko": "ko",
	"chi": "zh", "zho": "zh", "zh": "zh",
	"pol": "pl", "pl": "pl",
	"dut": "nl", "nld": "nl", "nl": "nl",
	"ara": "ar", "ar": "ar",
}

func parseOpenLibraryLanguage(langs []string) model.NullLanguage {
	if len(langs) == 0 {
		return model.NullLanguage{}
	}
	found := ""
	for _, raw := range langs {
		code := openLibraryLangMap[strings.ToLower(strings.TrimSpace(raw))]
		if code == "" {
			continue
		}
		if found == "" {
			found = code
		} else if found != code {
			return model.NullLanguage{}
		}
	}
	if found == "" {
		return model.NullLanguage{}
	}
	return model.ParseLanguage(found)
}
