package classifier

import (
	"context"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
)

// LookupTMDBByID fetches full TMDB movie/TV details by canonical numeric TMDB ID.
func LookupTMDBByID(ctx context.Context, client tmdb.Client, ct model.ContentType, id int64) (model.Content, error) {
	if client == nil || id <= 0 {
		return model.Content{}, classification.ErrUnmatched
	}
	return tmdbContentByID(ctx, client, ct == model.ContentTypeTvShow, id)
}

type searchIncludeAdultKey struct{}

// WithSearchIncludeAdult controls whether live TMDB searches include adult
// titles. When unset, LookupTMDBBySearch defaults to false (exclude adult).
func WithSearchIncludeAdult(ctx context.Context, includeAdult bool) context.Context {
	return context.WithValue(ctx, searchIncludeAdultKey{}, includeAdult)
}

func searchIncludeAdult(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, ok := ctx.Value(searchIncludeAdultKey{}).(bool)
	if !ok {
		return false
	}
	return v
}

// LookupTMDBBySearch queries TMDB and ranks candidates using the same fuzzy,
// anti-false-attach, English-language tie-break, episode-feasibility, and
// no-year ambiguity-abstention rules as LocalSearch.
func LookupTMDBBySearch(
	ctx context.Context,
	client tmdb.Client,
	ct model.ContentType,
	title string,
	year model.Year,
	episodes model.Episodes,
	preferEnglish bool,
	abstainAmbiguousNoYear bool,
) (model.Content, error) {
	if client == nil || title == "" {
		return model.Content{}, classification.ErrUnmatched
	}
	queryYear := int(year)

	includeAdult := searchIncludeAdult(ctx)

	if ct == model.ContentTypeTvShow {
		res, err := client.SearchTv(ctx, tmdb.SearchTvRequest{
			Query:        title,
			IncludeAdult: includeAdult,
		})
		if err != nil {
			return model.Content{}, err
		}
		ranked, scored := rankMatchCandidatesScored[tmdb.SearchTvResult](
			title,
			res.Results,
			func(item tmdb.SearchTvResult) []string { return []string{item.Name, item.OriginalName} },
			func(item tmdb.SearchTvResult) int { return yearProximityPenalty(queryYear, yearFromDateString(item.FirstAirDate)) },
			func(item tmdb.SearchTvResult) candidateTieBreak {
				return candidateTieBreak{
					PreferLang: preferEnglish && item.OriginalLanguage == "en",
					Popularity: item.Popularity,
					VoteCount:  item.VoteCount,
				}
			},
			true,
		)
		if len(ranked) == 0 {
			return model.Content{}, classification.ErrUnmatched
		}
		if len(ranked) >= 2 && hasPositiveSeasonOrEpisode(episodes) {
			maxProbe := 3
			if len(ranked) < maxProbe {
				maxProbe = len(ranked)
			}
			for i := 0; i < maxProbe; i++ {
				det, derr := tmdbContentByID(ctx, client, true, ranked[i].ID)
				if derr != nil {
					continue
				}
				if strictOK, _ := contentEpisodeFeasibility(det, episodes); strictOK {
					return det, nil
				}
			}
		}
		if abstainAmbiguousNoYear && year.IsNil() && len(scored) >= 2 {
			a, b := scored[0], scored[1]
			if a.levDist == b.levDist && a.penalty == b.penalty && a.preferLang == b.preferLang {
				return model.Content{}, classification.ErrUnmatched
			}
		}
		return tmdbContentByID(ctx, client, true, ranked[0].ID)
	}

	if len(episodes) > 0 {
		return model.Content{}, classification.ErrUnmatched
	}
	res, err := client.SearchMovie(ctx, tmdb.SearchMovieRequest{
		Query:        title,
		IncludeAdult: includeAdult,
	})
	if err != nil {
		return model.Content{}, err
	}
	ranked, scored := rankMatchCandidatesScored[tmdb.SearchMovieResult](
		title,
		res.Results,
		func(item tmdb.SearchMovieResult) []string { return []string{item.Title, item.OriginalTitle} },
		func(item tmdb.SearchMovieResult) int { return yearProximityPenalty(queryYear, yearFromDateString(item.ReleaseDate)) },
		func(item tmdb.SearchMovieResult) candidateTieBreak {
			return candidateTieBreak{
				PreferLang: preferEnglish && item.OriginalLanguage == "en",
				Popularity: item.Popularity,
				VoteCount:  item.VoteCount,
			}
		},
		true,
	)
	if len(ranked) == 0 {
		return model.Content{}, classification.ErrUnmatched
	}
	if abstainAmbiguousNoYear && year.IsNil() && len(scored) >= 2 {
		a, b := scored[0], scored[1]
		if a.levDist == b.levDist && a.penalty == b.penalty && a.preferLang == b.preferLang {
			return model.Content{}, classification.ErrUnmatched
		}
	}
	return tmdbContentByID(ctx, client, false, ranked[0].ID)
}
