package classifier

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
)

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// tmdbContentByID fetches full content details for a chosen tmdb id, mapping a
// TMDB not-found to ErrUnmatched (the id was valid at search time but the
// details endpoint 404s — treat as no match, not a hard error).
func tmdbContentByID(ctx context.Context, client tmdb.Client, isTV bool, id int64) (model.Content, error) {
	if isTV {
		content, _, err := tmdbSeriesByID(ctx, client, id)
		return content, err
	}
	content, _, err := tmdbMovieByID(ctx, client, id)
	return content, err
}

func tmdbMovieByID(ctx context.Context, client tmdb.Client, id int64) (model.Content, tmdb.MovieDetailsResponse, error) {
	d, err := client.MovieDetails(ctx, tmdb.MovieDetailsRequest{
		ID:               id,
		AppendToResponse: []string{"alternative_titles", "translations"},
	})
	if errors.Is(err, tmdb.ErrNotFound) {
		err = classification.ErrUnmatched
	}
	if err != nil {
		return model.Content{}, d, err
	}
	content, err := tmdb.MovieDetailsToMovieModel(d)
	return content, d, err
}

func tmdbSeriesByID(ctx context.Context, client tmdb.Client, id int64) (model.Content, tmdb.TvDetailsResponse, error) {
	d, err := client.TvDetails(ctx, tmdb.TvDetailsRequest{
		SeriesID:         id,
		AppendToResponse: []string{"external_ids", "alternative_titles", "translations"},
	})
	if errors.Is(err, tmdb.ErrNotFound) {
		err = classification.ErrUnmatched
	}
	if err != nil {
		return model.Content{}, d, err
	}
	content, err := tmdb.TvShowDetailsToTvShowModel(d)
	return content, d, err
}

// PremieredAfter reports whether a show is known to have started after an
// episode aired. A missing or partial date is not evidence. One day is allowed
// for time zones.
func PremieredAfter(premiere, aired model.Date) bool {
	return premiere.IsValid() && aired.IsValid() && calendarDay(premiere).After(calendarDay(aired).AddDate(0, 0, 1))
}

func calendarDay(d model.Date) time.Time {
	return time.Date(int(d.Year), time.Month(d.Month), int(d.Day), 0, 0, 0, 0, time.UTC)
}

// parseDate returns an invalid date for anything but a full ISO date.
func parseDate(s string) model.Date {
	d, err := model.NewDateFromIsoString(s)
	if err != nil {
		return model.Date{}
	}
	return d
}

// onAirAt is onAir for the day an episode aired, as far as the day is known.
func onAirAt(d tmdb.TvDetailsResponse, year int, aired model.Date) bool {
	return onAir(d, year) && !PremieredAfter(parseDate(d.FirstAirDate), aired) &&
		(d.InProduction || !PremieredAfter(aired, parseDate(d.LastAirDate)))
}

// airedAt reports whether TMDB shows that a show was on air at the time, where
// onAirAt only reports that nothing speaks against it. The last episode of a
// running show can be missing from TMDB, but not for over a year.
func airedAt(d tmdb.TvDetailsResponse, year int, aired model.Date) bool {
	first, last := yearFromDateString(d.FirstAirDate), yearFromDateString(d.LastAirDate)
	if year == 0 || first == 0 || !onAirAt(d, year, aired) {
		return false
	}
	if d.InProduction {
		return last == 0 || last >= year-1
	}
	return last > 0 && (!aired.IsValid() || parseDate(d.LastAirDate).IsValid())
}

// endedIn reports whether a show ended in the year, so that the year does not
// tell whether an episode of it could still air.
func endedIn(d tmdb.TvDetailsResponse, year int) bool {
	return !d.InProduction && yearFromDateString(d.LastAirDate) == year
}

// seasonsReach reports whether a stored show has the seasons to have run until
// the day, at about one a year. Stored rows have no better evidence of that.
func seasonsReach(c model.Content, aired model.Date) bool {
	for _, a := range c.Attributes {
		if a.Source == model.SourceTmdb && a.Key == tmdb.AttrKeyNumberOfSeasons {
			n, err := strconv.Atoi(a.Value)
			return err == nil && n > 0 && !c.ReleaseYear.IsNil() && int(c.ReleaseYear)+n >= int(aired.Year)
		}
	}
	return false
}

// keepLikely returns the stored show when TMDB named no better one for the year.
// The day alone cannot confirm it, so that fails with err.
func (q tmdbTitleQuery) keepLikely(err error) (model.Content, error) {
	if q.likely != nil && !q.airDate.IsValid() {
		return *q.likely, nil
	}
	return model.Content{}, err
}

// hasTitle reports whether the details of a work give the title asked for.
// Search results can be outdated.
func (q tmdbTitleQuery) hasTitle(c model.Content) bool {
	titles := []string{c.Title, c.OriginalTitle.String}
	for _, a := range c.Attributes {
		if strings.HasPrefix(a.Key, model.AltTitleAttributePrefix) {
			titles = append(titles, a.Value)
		}
	}
	want := normalizeTitleForMatch(foldTitlePunct(q.title))
	return want != "" && slices.ContainsFunc(titles, func(title string) bool {
		return normalizeTitleForMatch(foldTitlePunct(title)) == want
	})
}

const (
	rememberedTMDBTTL     = 5 * time.Minute
	rememberedTMDBAnswers = 512
)

type rememberedAnswer struct {
	value   any
	err     error
	expires time.Time
}

// rememberingClient does not ask TMDB the same again for a few minutes.
type rememberingClient struct {
	tmdb.Client
	mu      sync.Mutex
	answers map[string]rememberedAnswer
}

// RememberTMDB returns a client that keeps the searches and details it fetched
// for a few minutes, so that several questions about one title, such as the days
// of a daily show, share them. Failures other than "not found" are not kept.
func RememberTMDB(client tmdb.Client) tmdb.Client {
	if _, ok := client.(*rememberingClient); ok || client == nil {
		return client
	}
	return &rememberingClient{Client: client, answers: make(map[string]rememberedAnswer)}
}

func remembered[Q, R any](ctx context.Context, c *rememberingClient, req Q, ask func(context.Context, Q) (R, error)) (R, error) {
	key := fmt.Sprintf("%T:%#v", req, req)
	c.mu.Lock()
	known, ok := c.answers[key]
	c.mu.Unlock()
	if ok && time.Now().Before(known.expires) {
		return known.value.(R), known.err
	}
	r, err := ask(ctx, req)
	if err == nil || errors.Is(err, tmdb.ErrNotFound) {
		c.mu.Lock()
		if len(c.answers) >= rememberedTMDBAnswers {
			clear(c.answers)
		}
		c.answers[key] = rememberedAnswer{value: r, err: err, expires: time.Now().Add(rememberedTMDBTTL)}
		c.mu.Unlock()
	}
	return r, err
}

func (c *rememberingClient) SearchTv(ctx context.Context, req tmdb.SearchTvRequest) (tmdb.SearchTvResponse, error) {
	return remembered(ctx, c, req, c.Client.SearchTv)
}

func (c *rememberingClient) SearchMovie(ctx context.Context, req tmdb.SearchMovieRequest) (tmdb.SearchMovieResponse, error) {
	return remembered(ctx, c, req, c.Client.SearchMovie)
}

func (c *rememberingClient) TvDetails(ctx context.Context, req tmdb.TvDetailsRequest) (tmdb.TvDetailsResponse, error) {
	return remembered(ctx, c, req, c.Client.TvDetails)
}

func (c *rememberingClient) MovieDetails(ctx context.Context, req tmdb.MovieDetailsRequest) (tmdb.MovieDetailsResponse, error) {
	return remembered(ctx, c, req, c.Client.MovieDetails)
}

// A season cannot start after its episode. An ordinary release year may
// identify the series premiere instead, so only compare known air dates.
func (q tmdbTitleQuery) seasonStartsLater(d tmdb.TvDetailsResponse) bool {
	if q.season == 0 || !q.airDate.IsValid() && (!q.dated || q.year.IsNil()) {
		return false
	}
	for _, s := range d.Seasons {
		if s.SeasonNumber == q.season {
			if q.airDate.IsValid() {
				return PremieredAfter(parseDate(s.AirDate), q.airDate)
			}
			return yearFromDateString(s.AirDate) > int(q.year)
		}
	}
	return false
}

// seasonAiredIn reports whether TMDB dates one of the named seasons to the year.
// A show that paused does not air one season a year.
func seasonAiredIn(d tmdb.TvDetailsResponse, episodes model.Episodes, year int) bool {
	for _, s := range d.Seasons {
		if _, named := episodes[s.SeasonNumber]; named && s.SeasonNumber > 0 && yearFromDateString(s.AirDate) == year {
			return true
		}
	}
	return false
}

func producedIn(d tmdb.MovieDetailsResponse, country string) bool {
	for _, c := range d.ProductionCountries {
		if strings.EqualFold(c.Iso3166_1, country) {
			return true
		}
	}
	return false
}

// filmOfCountry returns the one film of that exact title and year that was
// produced in the named country. TMDB search results do not list countries.
func (q tmdbTitleQuery) filmOfCountry(ctx context.Context, client tmdb.Client, ranked []tmdbCandidate, scores []scoredMatchCandidate) (model.Content, error) {
	const film = model.ContentTypeMovie
	var kept []scoredMatchCandidate
	var contents []model.Content
	probes := 0
	for i, c := range scores {
		if c.levDist > 0 || !c.stands(film, q.title, q.exactOnly) {
			continue
		}
		if probes++; probes > maxTieProbes {
			return model.Content{}, classification.ErrUnmatched
		}
		content, details, err := tmdbMovieByID(ctx, client, ranked[i].id)
		if errors.Is(err, classification.ErrUnmatched) {
			continue
		}
		if err != nil {
			return model.Content{}, err
		}
		if producedIn(details, q.country) && q.hasTitle(content) && yearProximityPenalty(int(q.year), int(content.ReleaseYear)) <= 1 {
			kept, contents = append(kept, c), append(contents, content)
		}
	}
	if len(kept) == 0 || ambiguousTop(film, kept, q.yearKnown()) {
		return model.Content{}, classification.ErrUnmatched
	}
	return contents[0], nil
}

// nextDatedFilm is used when a film's details contradict the year its search
// result gave. It returns the next film of that exact title, if the details of
// that one agree with the year in the release name.
func (q tmdbTitleQuery) nextDatedFilm(ctx context.Context, client tmdb.Client, ranked []tmdbCandidate, scores []scoredMatchCandidate) (model.Content, error) {
	i := slices.IndexFunc(scores, func(c scoredMatchCandidate) bool {
		return c.levDist == 0 && c.stands(model.ContentTypeMovie, q.title, q.exactOnly)
	})
	if i < 0 || ambiguousTop(model.ContentTypeMovie, scores[i:], q.yearKnown()) {
		return model.Content{}, classification.ErrUnmatched
	}
	content, err := tmdbContentByID(ctx, client, false, ranked[i].id)
	if err == nil && yearProximityPenalty(int(q.year), int(content.ReleaseYear)) > 1 {
		err = classification.ErrUnmatched
	}
	if err != nil {
		return model.Content{}, err
	}
	return content, nil
}
