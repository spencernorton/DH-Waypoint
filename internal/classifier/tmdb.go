package classifier

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
)

// Both processing paths rank the same title evidence. Legacy classification
// can fall back to a popular hit, while mapped admission requires a safe match.
type tmdbTitleQuery struct {
	title                              string
	year                               model.Year
	season                             int
	dated                              bool
	fuzzy, includeAdult, preferEnglish bool
	exactOnly                          bool
	country                            string
	countryOnly                        bool
	likely                             *model.Content // the stored show to keep unless a namesake was on air instead
	airDate                            model.Date
	local                              []tmdbCandidate
}

func (q tmdbTitleQuery) yearKnown() bool { return !q.year.IsNil() && !q.dated }

// airYear is the year the named episode aired, if the name tells: "Show
// 2026.03.02" or "Show S2026E10". Otherwise it is zero.
func (q tmdbTitleQuery) airYear() int {
	switch {
	case q.dated:
		return int(q.year)
	case q.season >= 1900:
		return q.season
	}
	return 0
}

type tmdbCandidate struct {
	id      int64
	titles  []string
	penalty int
	tie     candidateTieBreak
	stored  *model.Content // the row a local candidate came from
}

func (q tmdbTitleQuery) search(ctx context.Context, client tmdb.Client, tv bool) ([]tmdbCandidate, []scoredMatchCandidate, error) {
	hits, err := q.hits(ctx, client, tv)
	if err != nil {
		return nil, nil, err
	}
	return q.rank(hits)
}

func (q tmdbTitleQuery) hits(ctx context.Context, client tmdb.Client, tv bool) ([]tmdbCandidate, error) {
	var exactYear model.Year
	if !q.fuzzy {
		exactYear = q.year
	}
	var hits []tmdbCandidate
	add := func(id int64, title, original, date, lang string, popularity float32, votes int64) {
		penalty := yearProximityPenalty(int(q.year), yearFromDateString(date))
		if tv {
			penalty = seriesYearPenalty(int(q.year), yearFromDateString(date), q.season, q.dated)
		}
		hits = append(hits, tmdbCandidate{
			id: id, titles: []string{title, original},
			penalty: penalty,
			tie:     candidateTieBreak{PreferLang: q.preferEnglish && lang == "en", Popularity: popularity, VoteCount: votes, OwnTitles: 2},
		})
	}
	if tv {
		r, err := client.SearchTv(ctx, tmdb.SearchTvRequest{Query: q.title, IncludeAdult: q.includeAdult, FirstAirDateYear: exactYear})
		if err != nil {
			return nil, err
		}
		for _, v := range r.Results {
			if q.country == "" || slices.Contains(v.OriginCountry, q.country) {
				add(v.ID, v.Name, v.OriginalName, v.FirstAirDate, v.OriginalLanguage, v.Popularity, v.VoteCount)
			}
		}
	} else {
		r, err := client.SearchMovie(ctx, tmdb.SearchMovieRequest{Query: q.title, IncludeAdult: q.includeAdult, Year: exactYear})
		if err != nil {
			return nil, err
		}
		for _, v := range r.Results {
			add(v.ID, v.Title, v.OriginalTitle, v.ReleaseDate, v.OriginalLanguage, v.Popularity, v.VoteCount)
		}
	}
	for _, l := range q.local {
		if i := slices.IndexFunc(hits, func(h tmdbCandidate) bool { return h.id == l.id }); i >= 0 {
			hits[i].titles, hits[i].stored = append(hits[i].titles, l.titles...), l.stored // its former title included
		} else if !tv || q.country == "" {
			// Only the TV search hit can confirm a requested country of origin.
			hits = append(hits, l)
		}
	}
	return hits, nil
}

func (q tmdbTitleQuery) rank(hits []tmdbCandidate) ([]tmdbCandidate, []scoredMatchCandidate, error) {
	ranked, scores := rankMatchCandidatesScored(q.title, q.year, hits,
		func(h tmdbCandidate) []string { return h.titles },
		func(h tmdbCandidate) int { return h.penalty },
		func(h tmdbCandidate) candidateTieBreak { return h.tie }, q.fuzzy)
	if len(ranked) == 0 {
		return nil, nil, classification.ErrUnmatched
	}
	return ranked, scores, nil
}

const maxSeriesProbes = 3

func (c executionContext) tmdbSearchTitle(title string, year model.Year, tv bool) (model.Content, error) {
	q := tmdbTitleQuery{title: title, year: year, season: latestSeason(c.result.Episodes), fuzzy: c.fuzzyMatchEnabled, includeAdult: true}
	ranked, _, err := q.search(c.Context, c.tmdbClient, tv)
	if err != nil {
		return model.Content{}, err
	}
	if !tv || len(ranked) == 1 || !hasPositiveSeasonOrEpisode(c.result.Episodes) {
		return tmdbContentByID(c.Context, c.tmdbClient, tv, ranked[0].id)
	}

	// Keep the legacy fallback to the first available series when no
	// candidate confirms the episode. The admission path abstains instead.
	var fallback model.Content
	var firstErr error
	for _, hit := range ranked[:min(maxSeriesProbes, len(ranked))] {
		content, err := tmdbContentByID(c.Context, c.tmdbClient, true, hit.id)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if ok, _ := contentEpisodeFeasibility(content, c.result.Episodes); ok {
			return content, nil
		}
		if fallback.ID == "" {
			fallback = content
		}
	}
	if fallback.ID != "" {
		return fallback, nil
	}
	return model.Content{}, firstErr
}

func yearFromDateString(s string) int {
	part, _, _ := strings.Cut(s, "-")
	year, err := strconv.Atoi(part)
	if err != nil {
		return 0
	}
	return year
}

func (c executionContext) tmdbGetTMDBIDByExternalID(ref model.ContentRef) (int64, error) {
	return findTMDBIDByExternalID(c.Context, c.tmdbClient, ref)
}

func findTMDBIDByExternalID(ctx context.Context, client tmdb.Client, ref model.ContentRef) (int64, error) {
	externalSource, externalID, externalSourceErr := tmdb.ExternalSource(ref)
	if externalSourceErr != nil {
		return 0, externalSourceErr
	}

	byIDResult, byIDErr := client.FindByID(ctx, tmdb.FindByIDRequest{
		ExternalSource: externalSource,
		ExternalID:     externalID,
	})
	if byIDErr != nil {
		return 0, byIDErr
	}

	switch ref.Type {
	case model.ContentTypeMovie, model.ContentTypeXxx:
		if len(byIDResult.MovieResults) == 0 {
			return 0, classification.ErrUnmatched
		}

		return byIDResult.MovieResults[0].ID, nil
	case model.ContentTypeTvShow:
		if len(byIDResult.TvResults) == 0 {
			return 0, classification.ErrUnmatched
		}

		return byIDResult.TvResults[0].ID, nil
	default:
		return 0, classification.ErrUnmatched
	}
}
