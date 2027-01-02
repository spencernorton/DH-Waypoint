package classifier

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/database/fts"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

const (
	localSearchNarrowLimit = 10
	localSearchBroadLimit  = 40
)

type LocalSearch interface {
	ContentByID(context.Context, model.ContentRef) (model.Content, error)
	ContentBySearch(context.Context, model.ContentType, string, model.Year) (model.Content, error)
	// ContentCandidatesBySearch returns up to limit locally stored content
	// rows matching the title (ranked full-text search over titles incl.
	// alt_title:* attributes), for callers that do their own candidate
	// selection. No Levenshtein filter is applied.
	ContentCandidatesBySearch(context.Context, model.ContentType, string, model.Year, int) ([]model.Content, error)
}

type localSearch struct {
	search.Search
	// altTitleMatch extends Levenshtein matching to alt_title:* attributes
	// (config AltTitleMatch; default false).
	altTitleMatch bool
	// fuzzyMatchEnabled mirrors Config.FuzzyMatchEnabled; activates ±1 year
	// retrieval window and the fuzzy scoring path.
	fuzzyMatchEnabled bool
	attributesOnly    bool
}

// NewLocalSearch wraps a database search with the classifier's local candidate
// and alias policy. The shared semaphore bounds its database work; no metadata
// API or model client is constructed.
func NewLocalSearch(backend search.Search, cfg Config) LocalSearch {
	return newLocalSearch(backend, cfg, false)
}

// NewAdmissionSearch keeps all attributes used for identification, episode
// feasibility, alternate-title resolution, and curation, without fetching
// collections or source descriptions.
func NewAdmissionSearch(backend search.Search, cfg Config) LocalSearch {
	cfg.AltTitleMatch = true
	return newLocalSearch(backend, cfg, true)
}

func newLocalSearch(backend search.Search, cfg Config, attributesOnly bool) LocalSearch {
	if backend == nil {
		return nil
	}
	return localSearchSemaphore{
		search:    localSearch{Search: backend, attributesOnly: attributesOnly, altTitleMatch: cfg.AltTitleMatch, fuzzyMatchEnabled: cfg.FuzzyMatchEnabled},
		semaphore: make(chan struct{}, 1),
	}
}

// contentMatchCandidates returns the title strings a search result may be
// matched against: the canonical title, the original title, and — when
// altTitleMatch is enabled — any stored alternative/translated titles.
func contentMatchCandidates(item search.ContentResultItem, altTitleMatch bool) []string {
	candidates := []string{item.Title}
	if item.OriginalTitle.Valid {
		candidates = append(candidates, item.OriginalTitle.String)
	}

	if altTitleMatch {
		for _, a := range item.Attributes {
			if strings.HasPrefix(a.Key, model.AltTitleAttributePrefix) {
				candidates = append(candidates, a.Value)
			}
		}
	}

	return candidates
}

func (l localSearch) hydration() query.Option {
	if l.attributesOnly {
		return search.ContentAttributesOnly()
	}
	return query.Options(search.ContentDefaultPreload(), search.ContentDefaultHydrate())
}

func (l localSearch) ContentByID(ctx context.Context, ref model.ContentRef) (model.Content, error) {
	options := []query.Option{
		query.Where(
			search.ContentTypeCriteria(ref.Type),
		),
		l.hydration(),
		query.Limit(1),
	}
	if ref.Source == model.SourceTmdb || ref.Source == model.SourceOpenLibrary || ref.Source == model.SourceHardcover {
		options = append(options, query.Where(
			search.ContentCanonicalIdentifierCriteria(model.ContentRef{
				Source: ref.Source,
				ID:     ref.ID,
			}),
		))
	} else if ref.Source == model.SourceIGDB || ref.Source == model.SourceSteam || ref.Source == model.SourceNoIntro || ref.Source == model.SourceRedump {
		options = append(options, query.Where(
			search.ContentIdentifierCriteria(model.ContentRef{
				Type:   ref.Type,
				Source: ref.Source,
				ID:     ref.ID,
			}),
		))
	} else {
		options = append(options, query.Where(
			search.ContentAlternativeIdentifierCriteria(model.ContentRef{
				Source: ref.Source,
				ID:     ref.ID,
			}),
		))
	}

	result, err := l.Content(ctx, options...)
	if err != nil {
		return model.Content{}, err
	}

	if len(result.Items) == 0 {
		return model.Content{}, classification.ErrUnmatched
	}

	return result.Items[0].Content, nil
}

func (l localSearch) ContentBySearch(
	ctx context.Context,
	ct model.ContentType,
	baseTitle string,
	year model.Year,
) (model.Content, error) {
	items, searchErr := l.contentCandidates(ctx, ct, baseTitle, year, localSearchBroadLimit)
	if searchErr != nil {
		return model.Content{}, searchErr
	}

	episodes := searchEpisodesFromContext(ctx)
	abstainAmbig := abstainAmbiguousNoYearFromContext(ctx)
	checkSeasons := ct == model.ContentTypeTvShow && hasPositiveSeasonOrEpisode(episodes)
	filtered := items
	misfit := make(map[model.ContentRef]int)
	if checkSeasons {
		filtered = items[:0]
		for _, item := range items {
			misfit[item.Content.Ref()] = seasonMisfit(item.Content, episodes)
			if misfit[item.Content.Ref()] < seasonsMissing || abstainAmbig {
				filtered = append(filtered, item)
			}
		}
	}

	dated := searchAirDatedFromContext(ctx)
	airDate := searchAirDateFromContext(ctx)
	yearPenalty := localContentYearPenalty(ct, year, latestSeason(episodes), dated)
	baseYearPenalty := func(item search.ContentResultItem) int {
		if ct == model.ContentTypeTvShow && PremieredAfter(item.Content.ReleaseDate, airDate) {
			return incompatibleYearPenalty
		}
		return yearPenalty(item)
	}
	preferEnglish := preferEnglishFromContext(ctx)
	tieBreak := func(item search.ContentResultItem) candidateTieBreak {
		var pop float32
		if item.Popularity.Valid {
			pop = item.Popularity.Float32
		}
		var votes int64
		if item.VoteCount.Valid {
			votes = int64(item.VoteCount.Uint)
		}
		prefLang := preferEnglish && item.OriginalLanguage.Valid && item.OriginalLanguage.Language == model.Language("en")
		own := 1
		if item.OriginalTitle.Valid {
			own = 2
		}
		listed := slices.ContainsFunc(item.Attributes, func(a model.ContentAttribute) bool { return a.Source == model.SourceTvdb })
		return candidateTieBreak{
			PreferLang: prefLang, Popularity: pop, VoteCount: votes, OwnTitles: own,
			Unlisted: ct == model.ContentTypeTvShow && !listed,
		}
	}
	ranked, scored := rankMatchCandidatesScored[search.ContentResultItem](
		baseTitle,
		year,
		filtered,
		func(item search.ContentResultItem) []string {
			return contentMatchCandidates(item, l.altTitleMatch)
		},
		func(item search.ContentResultItem) int {
			penalty := baseYearPenalty(item) + misfit[item.Content.Ref()]
			if !abstainAmbig && penalty < incompatibleYearPenalty {
				penalty *= 10 // without a tie rule, votes must not outweigh a better fit
			}
			return penalty
		},
		tieBreak,
		l.fuzzyMatchEnabled,
	)
	if len(ranked) == 0 {
		return model.Content{}, classification.ErrUnmatched
	}
	if !abstainAmbig {
		return ranked[0].Content, nil
	}
	exactOnly := searchExactTitleFromContext(ctx)
	if !scored[0].stands(ct, baseTitle, exactOnly) {
		return model.Content{}, classification.ErrUnmatched
	}
	best := ranked[0].Content
	ambiguous := ambiguousTop(ct, scored, !year.IsNil() && !dated)
	short := misfit[best.Ref()]
	// A show saved before season counts were kept has old votes as well, so
	// they cannot settle which of several namesakes is meant.
	outdated := false
	if ct == model.ContentTypeTvShow {
		for i, c := range scored {
			outdated = outdated || c.levDist <= scored[0].levDist && c.penalty < incompatibleYearPenalty && !seasonsKnown(ranked[i].Content)
		}
	}
	// TMDB may know a namesake of the named year, or a work of that very title. The
	// own title a year off is no reason to ask: films are often shown a year early.
	yearOff := baseYearPenalty(ranked[0])
	distant := yearOff >= distantYearPenalty
	loose := scored[0].levDist > 0 || scored[0].alias && yearOff > 0
	// Stored rows do not tell when a show ended, so only TMDB knows which of
	// several namesakes was on air when an episode known by its date aired. A
	// namesake of a later year is no reason to ask.
	ended := ct == model.ContentTypeTvShow && (dated || latestSeason(episodes) >= 1900) && !exactOnly && scored[0].levDist == 0
	if ended {
		ended = false
		for i, c := range scored[1:] {
			ended = ended || c.levDist == 0 && yearPenalty(ranked[i+1]) < incompatibleYearPenalty
		}
	}
	// The day is weighed only to replace another answer, which takes proof.
	ended = ended || airDate.IsValid()
	if ambiguous || outdated || distant || loose || ended || short > 0 {
		tie := &AmbiguousTitleError{airOnly: !(ambiguous || outdated || distant || loose || short > 0)}
		if !ambiguous && !(exactOnly && distant) && (short == 0 || short < seasonsMissing && !exactOnly) &&
			(!airDate.IsValid() || seasonsReach(best, airDate)) {
			tie.Likely = &best
		}
		for _, item := range ranked {
			if id, err := strconv.ParseInt(item.ID, 10, 64); err == nil && item.Source == model.SourceTmdb {
				tie.candidates = append(tie.candidates, tmdbCandidate{
					id: id, titles: contentMatchCandidates(item, l.altTitleMatch), penalty: yearPenalty(item), tie: tieBreak(item), stored: &item.Content,
				})
			}
		}
		return model.Content{}, tie
	}

	return best, nil
}

type contentSearchPass struct {
	query   string
	limit   int
	useYear bool
}

func (l localSearch) contentCandidates(
	ctx context.Context,
	ct model.ContentType,
	title string,
	year model.Year,
	limit int,
) ([]search.ContentResultItem, error) {
	if limit <= 0 {
		limit = localSearchNarrowLimit
	}

	passes := localContentSearchPasses(title, ct, year, l.fuzzyMatchEnabled, limit)
	items := make([]search.ContentResultItem, 0, limit)
	seen := make(map[model.ContentRef]struct{}, limit)

	normQuery := normalizeTitleForMatch(foldTitlePunct(title))
	for passIdx, pass := range passes {
		if pass.query == "" {
			continue
		}

		result, searchErr := l.contentSearchPass(ctx, ct, year, pass)
		if searchErr != nil {
			return nil, searchErr
		}

		exactYearHit := false
		for _, item := range result.Items {
			ref := item.Content.Ref()
			if _, ok := seen[ref]; ok {
				continue
			}
			seen[ref] = struct{}{}
			items = append(items, item)
			if passIdx == 0 && ct != model.ContentTypeTvShow && !year.IsNil() && item.Content.ReleaseYear == year && normQuery != "" {
				for _, candTitle := range contentMatchCandidates(item, l.altTitleMatch) {
					if normalizeTitleForMatch(foldTitlePunct(candTitle)) == normQuery {
						exactYearHit = true
						break
					}
				}
			}
		}
		// Fast-path for movies: when the exact quoted phrase + exact release
		// year already yielded a normalized exact-title hit, skip broader FTS
		// passes. TV keeps the full search so episode-feasibility filtering can
		// disambiguate reboots from older multi-season series.
		if exactYearHit {
			break
		}
	}

	return items, nil
}

func localContentYearPenalty(
	ct model.ContentType,
	year model.Year,
	season int,
	dated bool,
) func(search.ContentResultItem) int {
	queryYear := int(year)
	return func(item search.ContentResultItem) int {
		if ct == model.ContentTypeTvShow {
			return seriesYearPenalty(queryYear, int(item.Content.ReleaseYear), season, dated)
		}
		return yearProximityPenalty(queryYear, int(item.Content.ReleaseYear))
	}
}

func (l localSearch) contentSearchPass(
	ctx context.Context,
	ct model.ContentType,
	year model.Year,
	pass contentSearchPass,
) (search.ContentResult, error) {
	options := []query.Option{
		query.Where(search.ContentTypeCriteria(ct)),
		query.SearchString(pass.query),
		query.OrderByQueryStringRank(),
		query.Limit(uint(pass.limit)),
		l.hydration(),
	}
	if pass.useYear && !year.IsNil() {
		delta := 0
		if l.fuzzyMatchEnabled {
			delta = 1
		}
		options = append(options, query.Where(search.ContentReleaseYearWindowCriteria(year, delta)))
	}

	return l.Content(ctx, options...)
}

func localContentSearchPasses(
	title string,
	ct model.ContentType,
	year model.Year,
	fuzzyMatchEnabled bool,
	limit int,
) []contentSearchPass {
	if limit <= 0 {
		limit = localSearchNarrowLimit
	}

	queries := localContentSearchQueries(title, fuzzyMatchEnabled)
	passes := make([]contentSearchPass, 0, len(queries)*2)
	for i, q := range queries {
		passLimit := localSearchNarrowLimit
		if i >= 2 {
			passLimit = localSearchBroadLimit
		}
		if passLimit > limit {
			passLimit = limit
		}
		passes = append(passes, contentSearchPass{
			query:   q,
			limit:   passLimit,
			useYear: true,
		})
	}

	// TV torrent years often come from episode air dates or release names, not
	// the series premiere year. If year-filtered retrieval misses the correct
	// show, a second local-only pass without the date filter gives the scorer a
	// chance to pick the exact title. Movies keep the year guard.
	if !year.IsNil() && ct == model.ContentTypeTvShow {
		for _, q := range queries {
			passes = append(passes, contentSearchPass{
				query:   q,
				limit:   min(limit, localSearchBroadLimit),
				useYear: false,
			})
		}
	}

	return passes
}

func localContentSearchQueries(title string, fuzzyMatchEnabled bool) []string {
	title = strings.TrimSpace(strings.ReplaceAll(title, "\"", " "))
	if title == "" {
		return nil
	}

	queries := []string{fmt.Sprintf("\"%s\"", title)}
	if fuzzyMatchEnabled {
		tokens := dedupeStrings(fts.TokenizeFlat(title))
		if len(tokens) > 0 {
			queries = append(queries, strings.Join(tokens, " "))
		}
		if significant := significantSearchTokens(tokens); len(significant) >= 2 {
			if q := strings.Join(significant, " | "); q != title {
				queries = append(queries, q)
			}
		}
	}
	return dedupeStrings(queries)
}

var weakSearchTokens = map[string]struct{}{
	"a": {}, "an": {}, "and": {}, "at": {}, "de": {}, "der": {}, "do": {}, "du": {},
	"el": {}, "for": {}, "in": {}, "la": {}, "le": {}, "les": {}, "of": {}, "on": {},
	"or": {}, "the": {}, "to": {}, "und": {}, "with": {},
}

func significantSearchTokens(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if _, weak := weakSearchTokens[tok]; !weak && len(tok) >= 2 {
			out = append(out, tok)
		}
	}
	if len(out) == 0 {
		return tokens
	}
	return out
}

func dedupeStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func (l localSearch) ContentCandidatesBySearch(
	ctx context.Context,
	ct model.ContentType,
	title string,
	year model.Year,
	limit int,
) ([]model.Content, error) {
	if limit <= 0 {
		limit = 5
	}

	items, searchErr := l.contentCandidates(ctx, ct, title, year, limit)
	if searchErr != nil {
		return nil, searchErr
	}
	if len(items) > limit {
		items = items[:limit]
	}

	out := make([]model.Content, 0, len(items))
	for _, item := range items {
		out = append(out, item.Content)
	}

	return out, nil
}

type searchCtxKey int

const (
	searchCtxPreferEnglish searchCtxKey = iota + 1
	searchCtxAbstainAmbiguousNoYear
	searchCtxAirDated
	searchCtxExactTitle
	searchCtxCountry
	searchCtxCountryOnly
	searchCtxAirDate
)

// WithSearchPreferEnglish instructs local candidate ranking to prefer
// English-original catalog entries on exact title ties (e.g. when a processor
// has confirmed English main audio on an ambiguous multi-country show title).
func WithSearchPreferEnglish(ctx context.Context, prefer bool) context.Context {
	return context.WithValue(ctx, searchCtxPreferEnglish, prefer)
}

// WithSearchAbstainAmbiguousNoYear instructs local search to abstain
// (returning classification.ErrUnmatched) when the best candidate's lead over a
// namesake is too small or, for a film, its year does not fit.
func WithSearchAbstainAmbiguousNoYear(ctx context.Context, abstain bool) context.Context {
	return context.WithValue(ctx, searchCtxAbstainAmbiguousNoYear, abstain)
}

// WithSearchAirDated marks the search year as the air date of an episode, as in
// "Show 2026.03.02", so it does not hint at when the show premiered.
func WithSearchAirDated(ctx context.Context, dated bool) context.Context {
	return context.WithValue(ctx, searchCtxAirDated, dated)
}

func searchAirDatedFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(searchCtxAirDated).(bool)
	return v
}

// WithSearchAirDate gives the day an episode aired, to replace the answer for
// its year. A match then needs evidence that it was on air that day.
func WithSearchAirDate(ctx context.Context, aired model.Date) context.Context {
	return context.WithValue(ctx, searchCtxAirDate, aired)
}

func searchAirDateFromContext(ctx context.Context) model.Date {
	v, _ := ctx.Value(searchCtxAirDate).(model.Date)
	return v
}

// WithSearchExactTitle refuses near misses. Callers set it for titles they guessed.
func WithSearchExactTitle(ctx context.Context) context.Context {
	return context.WithValue(ctx, searchCtxExactTitle, true)
}

func searchExactTitleFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(searchCtxExactTitle).(bool)
	return v
}

// WithSearchCountry limits live series searches to one country of origin, as an
// ISO 3166-1 code.
func WithSearchCountry(ctx context.Context, country string) context.Context {
	return context.WithValue(ctx, searchCtxCountry, country)
}

// WithSearchCountryOnly is WithSearchCountry for films as well. A film then
// matches only if TMDB lists the country among those that produced it.
func WithSearchCountryOnly(ctx context.Context, country string) context.Context {
	return context.WithValue(WithSearchCountry(ctx, country), searchCtxCountryOnly, true)
}

func searchCountryOnlyFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(searchCtxCountryOnly).(bool)
	return v
}

func searchCountryFromContext(ctx context.Context) string {
	v, _ := ctx.Value(searchCtxCountry).(string)
	return v
}

// WithSearchEpisodes exports episode-feasibility context propagation for
// external catalog mappers calling LocalSearch.ContentBySearch.
func WithSearchEpisodes(ctx context.Context, episodes model.Episodes) context.Context {
	return withSearchEpisodes(ctx, episodes)
}

func preferEnglishFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(searchCtxPreferEnglish).(bool)
	return v
}

func abstainAmbiguousNoYearFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(searchCtxAbstainAmbiguousNoYear).(bool)
	return v
}
