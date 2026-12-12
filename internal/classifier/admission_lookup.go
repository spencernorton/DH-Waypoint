package classifier

import (
	"context"
	"errors"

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
	v, _ := ctx.Value(searchIncludeAdultKey{}).(bool)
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
	tv := ct == model.ContentTypeTvShow
	if client == nil || title == "" || (!tv && len(episodes) > 0) {
		return model.Content{}, classification.ErrUnmatched
	}
	q := tmdbTitleQuery{title: title, year: year, fuzzy: true, includeAdult: searchIncludeAdult(ctx), preferEnglish: preferEnglish}
	ranked, scores, err := q.search(ctx, client, tv)
	if err != nil {
		return model.Content{}, err
	}

	checkTies := abstainAmbiguousNoYear && year.IsNil()
	if tv && hasPositiveSeasonOrEpisode(episodes) {
		return matchSeries(ctx, client, episodes, ranked, scores, checkTies)
	}
	if (!tv && scores[0].penalty > 1) || (checkTies && ambiguousTop(scores)) {
		return model.Content{}, classification.ErrUnmatched
	}
	content, err := tmdbContentByID(ctx, client, tv, ranked[0].id)
	// A search result may lack a year or have an outdated release date.
	if err == nil && !tv && yearProximityPenalty(int(year), int(content.ReleaseYear)) > 1 {
		return model.Content{}, classification.ErrUnmatched
	}
	return content, err
}

// Check the best feasible series and equally ranked rivals. Popularity
// cannot establish which namesake owns a yearless episode.
func matchSeries(ctx context.Context, client tmdb.Client, episodes model.Episodes, ranked []tmdbCandidate, scored []scoredMatchCandidate, checkTies bool) (model.Content, error) {
	var best model.Content
	bestIdx := -1
	for i, candidate := range ranked {
		if bestIdx >= 0 && (!checkTies || !sameAdmissionScore(scored[bestIdx], scored[i])) {
			break
		}
		if i == maxSeriesProbes {
			return model.Content{}, classification.ErrUnmatched
		}
		det, derr := tmdbContentByID(ctx, client, true, candidate.id)
		if errors.Is(derr, classification.ErrUnmatched) {
			continue
		}
		if derr != nil {
			return model.Content{}, derr
		}
		if strict, _ := contentEpisodeFeasibility(det, episodes); !strict {
			continue
		}
		if bestIdx >= 0 {
			return model.Content{}, classification.ErrUnmatched
		}
		best, bestIdx = det, i
	}
	if bestIdx < 0 {
		return model.Content{}, classification.ErrUnmatched
	}
	return best, nil
}

func ambiguousTop(scores []scoredMatchCandidate) bool {
	return len(scores) > 1 && sameAdmissionScore(scores[0], scores[1])
}

func sameAdmissionScore(a, b scoredMatchCandidate) bool {
	return a.levDist == b.levDist && a.penalty == b.penalty && a.preferLang == b.preferLang
}
