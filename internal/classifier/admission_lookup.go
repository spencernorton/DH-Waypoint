package classifier

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/titlenorm"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
)

// LookupTMDBByID fetches full TMDB movie/TV details by canonical numeric TMDB ID.
func LookupTMDBByID(ctx context.Context, client tmdb.Client, ct model.ContentType, id int64) (model.Content, error) {
	if client == nil || id <= 0 {
		return model.Content{}, classification.ErrUnmatched
	}
	return tmdbContentByID(ctx, client, ct == model.ContentTypeTvShow, id)
}

// LookupTMDBByExternalID resolves an IMDb or TVDB external identifier via TMDB
// /find and fetches the canonical TMDB movie or TV record.
func LookupTMDBByExternalID(ctx context.Context, client tmdb.Client, ref model.ContentRef) (model.Content, error) {
	if client == nil || ref.ID == "" {
		return model.Content{}, classification.ErrUnmatched
	}
	id, err := findTMDBIDByExternalID(ctx, client, ref)
	if err != nil {
		return model.Content{}, err
	}
	return tmdbContentByID(ctx, client, ref.Type == model.ContentTypeTvShow, id)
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

// AmbiguousTitleError is an ErrUnmatched that a live lookup may settle. The best
// local candidates were too close to call, or Likely won but its stored row, or a
// namesake's, is outdated or lacks the season. LookupTMDBBySearch weighs the
// candidates with its own hits, because TMDB search results carry no alternate
// titles.
type AmbiguousTitleError struct {
	// Likely is the match to use when TMDB cannot be asked, or when the day an
	// episode aired does not settle the tie. It is nil if there is none.
	Likely     *model.Content
	candidates []tmdbCandidate
	// airOnly is set if the one question is whether Likely was on air.
	airOnly bool
	// tied are the shows that TMDB's details could not tell apart.
	tied []model.Content
}

func (*AmbiguousTitleError) Error() string { return "ambiguous title" }

func (*AmbiguousTitleError) Unwrap() error { return classification.ErrUnmatched }

var numberedEpisodeRe = regexp.MustCompile(`^(?:episode|chapter|part|volume|act|day|week)(?: (?:\d+|one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|(?:thir|four|fif|six|seven|eigh|nine)teen|twenty))+$`)

// SettleByEpisode returns the one tied show whose named episode has a title that
// the release name also gives ("Show S11E05 The Tsuranga Conundrum").
func (e *AmbiguousTitleError) SettleByEpisode(ctx context.Context, client tmdb.Client, episodes model.Episodes, name string) (model.Content, error) {
	season := latestSeason(episodes)
	if len(episodes[season]) == 0 {
		return model.Content{}, classification.ErrUnmatched
	}
	name = " " + titlenorm.NormalizeTitleForMatch(foldTitlePunct(name)) + " "
	var found []model.Content
	for _, c := range e.tied {
		id, _ := strconv.ParseInt(c.ID, 10, 64)
		s, err := client.TvSeason(ctx, tmdb.TvSeasonRequest{SeriesID: id, Season: season})
		if err != nil && !errors.Is(err, tmdb.ErrNotFound) {
			return model.Content{}, err
		}
		for _, ep := range s.Episodes {
			title := titlenorm.NormalizeTitleForMatch(foldTitlePunct(ep.Name))
			letters := strings.Map(func(r rune) rune {
				if unicode.IsLetter(r) {
					return r
				}
				return -1
			}, title)
			// "Pilot", "Part 2" and "Chapter Thirteen" prove nothing, nor does the show's own name.
			if _, named := episodes[season][ep.EpisodeNumber]; named && len(letters) >= 8 && !numberedEpisodeRe.MatchString(title) &&
				strings.Contains(name, " "+title+" ") && !strings.Contains(titlenorm.NormalizeTitleForMatch(foldTitlePunct(c.Title)), title) {
				found = append(found, c)
				break
			}
		}
	}
	if len(found) != 1 {
		return model.Content{}, classification.ErrUnmatched
	}
	return found[0], nil
}

// LookupTMDBBySearch queries TMDB and ranks candidates using the same fuzzy,
// anti-false-attach, English-language tie-break, episode-feasibility, and
// ambiguity-abstention rules as LocalSearch. local is the tie LocalSearch
// reported for the same title, if any.
func LookupTMDBBySearch(
	ctx context.Context,
	client tmdb.Client,
	ct model.ContentType,
	title string,
	year model.Year,
	episodes model.Episodes,
	preferEnglish bool,
	abstainAmbiguousNoYear bool,
	local *AmbiguousTitleError,
) (model.Content, error) {
	tv := ct == model.ContentTypeTvShow
	client = RememberTMDB(client)
	if client == nil || title == "" || (!tv && len(episodes) > 0) {
		return model.Content{}, classification.ErrUnmatched
	}
	q := tmdbTitleQuery{
		title: title, year: year, season: latestSeason(episodes), dated: searchAirDatedFromContext(ctx), fuzzy: true,
		includeAdult: searchIncludeAdult(ctx), preferEnglish: preferEnglish,
		exactOnly: searchExactTitleFromContext(ctx) || searchCountryOnlyFromContext(ctx),
		country:   searchCountryFromContext(ctx), countryOnly: searchCountryOnlyFromContext(ctx), airDate: searchAirDateFromContext(ctx),
	}
	if local != nil {
		q.local = local.candidates
		if local.airOnly {
			q.likely = local.Likely
		}
	}
	hits, err := q.hits(ctx, client, tv)
	if err != nil {
		return model.Content{}, err
	}
	// The local fallback must also survive the country filter.
	if tv && q.country != "" && q.likely != nil && !slices.ContainsFunc(hits, q.isLikely) {
		q.likely = nil
	}
	if tv && q.countryOnly && len(hits) > 1 { // an alias may be the better known show
		if hits, err = withAliases(ctx, client, tv, hits); err != nil {
			return model.Content{}, err
		}
	}
	ranked, scores, err := q.rank(hits)
	if err != nil || !scores[0].stands(ct, title, q.exactOnly) {
		if hits, err = withAliases(ctx, client, tv, hits); err != nil {
			return model.Content{}, err
		}
		if ranked, scores, err = q.rank(hits); err != nil || scores[0].levDist > 0 {
			return q.keepLikely(classification.ErrUnmatched)
		}
	}

	if tv {
		return q.matchSeries(ctx, client, episodes, ranked, scores, abstainAmbiguousNoYear)
	}
	if !scores[0].stands(ct, title, q.exactOnly) {
		return model.Content{}, classification.ErrUnmatched
	}
	if q.countryOnly {
		return q.filmOfCountry(ctx, client, ranked, scores)
	}
	if abstainAmbiguousNoYear && ambiguousTop(ct, scores, q.yearKnown()) {
		return model.Content{}, &AmbiguousTitleError{}
	}
	content, err := tmdbContentByID(ctx, client, false, ranked[0].id)
	if ranked[0].stored != nil && errors.Is(err, classification.ErrUnmatched) && (scores[0].levDist == 0 || q.yearKnown() && scores[0].penalty == 0) {
		return *ranked[0].stored, nil // deleted, but releases still refer to it
	}
	// A search result may lack a year or have an outdated release date.
	if err == nil && yearProximityPenalty(int(year), int(content.ReleaseYear)) > 1 {
		return q.nextDatedFilm(ctx, client, ranked[1:], scores[1:])
	}
	return content, err
}

// maxAliasProbes bounds the details fetched to learn why TMDB returned hits
// whose own titles differ from the query.
const maxAliasProbes = 3

// withAliases adds alternate titles to the first hits whose year fits. TMDB
// searches those titles but does not return them.
func withAliases(ctx context.Context, client tmdb.Client, tv bool, hits []tmdbCandidate) ([]tmdbCandidate, error) {
	probes := 0
	for i, h := range hits {
		if fits := h.penalty <= 1 || tv && h.penalty < incompatibleYearPenalty; !fits || len(h.titles) > h.tie.OwnTitles {
			continue
		}
		if probes++; probes > maxAliasProbes {
			break
		}
		content, err := tmdbContentByID(ctx, client, tv, h.id)
		if errors.Is(err, classification.ErrUnmatched) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, a := range content.Attributes {
			if strings.HasPrefix(a.Key, model.AltTitleAttributePrefix) {
				hits[i].titles = append(hits[i].titles, a.Value)
			}
		}
	}
	return hits, nil
}

// maxTieProbes bounds the details fetched to tell apart shows of the same name.
// Franchises such as "The Masked Singer" have one per country.
const maxTieProbes = 8

func (q tmdbTitleQuery) isLikely(c tmdbCandidate) bool {
	return q.likely != nil && c.stored != nil && c.stored.ID == q.likely.ID
}

// matchSeries ranks shows of the same name by what their details tell: whether
// they have the named season, were on air at the time and are listed on TVDB. It
// then applies the same tie rule as the local search. A show that TMDB shows to
// have been on air goes before those that were not. Nothing less replaces
// q.likely, or the answer for the year if the day is asked.
func (q tmdbTitleQuery) matchSeries(ctx context.Context, client tmdb.Client, episodes model.Episodes, ranked []tmdbCandidate, scored []scoredMatchCandidate, checkTies bool) (model.Content, error) {
	const tv = model.ContentTypeTvShow
	var kept, deleted []scoredMatchCandidate
	ran := false // whether any of kept was on air, at the time if that is known
	contents := make([]model.Content, len(ranked))
	air := q.airYear()
	type airing struct{ possible, proven, inYear, endedInYear bool }
	airings := make([]airing, len(ranked))
	proven := func(c scoredMatchCandidate) bool { return airings[c.idx].proven }
	// best returns the content of a match. If the show ended in the year of the
	// episode and has a namesake, the day must tell which of them it was.
	best := func(i int) (model.Content, error) {
		if checkTies && q.dated && !q.airDate.IsValid() && airings[i].endedInYear {
			for j, c := range scored {
				if j != i && c.levDist == 0 && c.penalty < incompatibleYearPenalty {
					return model.Content{}, &AmbiguousTitleError{Likely: &contents[i]}
				}
			}
		}
		return contents[i], nil
	}
	if i := slices.IndexFunc(ranked, q.isLikely); i > 0 { // the other shows may not matter
		first, score := ranked[i], scored[i]
		ranked = slices.Insert(slices.Delete(slices.Clone(ranked), i, i+1), 0, first)
		scored = slices.Insert(slices.Delete(slices.Clone(scored), i, i+1), 0, score)
	}
	fits, probes := 0, 0
	skippedFuture := false
	for i, candidate := range ranked {
		c := scored[i]
		c.idx = i
		likely := q.isLikely(candidate)
		// Any show of that very title may matter until one is known to have been on air.
		settled := air == 0 || c.levDist > 0 || slices.ContainsFunc(kept, proven)
		if !likely && (!c.stands(tv, q.title, q.exactOnly) ||
			len(kept) > 0 && (!checkTies || settled && !tooClose(tv, kept[0], c, q.yearKnown()))) {
			continue
		}
		if probes++; probes > maxTieProbes {
			return q.keepLikely(&AmbiguousTitleError{})
		}
		content, details, err := tmdbSeriesByID(ctx, client, candidate.id)
		if errors.Is(err, classification.ErrUnmatched) {
			if candidate.stored == nil {
				continue
			}
			if likely {
				return *candidate.stored, nil // TMDB cannot tell when it was on air
			}
			// A guess needs the season, and a year that fits.
			misfit := seasonMisfit(*candidate.stored, episodes)
			if misfit == 0 && c.penalty < distantYearPenalty || !q.exactOnly && misfit < seasonsMissing {
				c.penalty += misfit
				contents[i], deleted = *candidate.stored, append(deleted, c)
				sort.Slice(deleted, func(i, j int) bool { return betterScoredCandidate(deleted[i], deleted[j]) })
			}
			continue
		}
		if err != nil {
			return model.Content{}, err
		}
		if q.countryOnly && !q.hasTitle(content) {
			continue
		}
		if q.seasonStartsLater(details) {
			skippedFuture = true
			fits++ // another namesake still needs proof, even if now alone
			continue
		}
		onAirThen := onAirAt(details, air, q.airDate)
		if likely {
			contents[i], airings[i].endedInYear = content, endedIn(details, air)
			if onAirThen {
				return best(i)
			}
			fits++
			continue
		}
		// The details are newer than a search result or a stored row.
		if premiere := yearFromDateString(details.FirstAirDate); premiere > 0 {
			c.penalty = seriesYearPenalty(int(q.year), premiere, q.season, q.dated)
			if q.yearKnown() && c.penalty == distantYearPenalty && seasonAiredIn(details, episodes, int(q.year)) {
				c.penalty = 1
			}
			if !c.stands(tv, q.title, q.exactOnly) {
				continue
			}
		}
		fits++
		aired := air
		if c.penalty >= distantYearPenalty && !q.year.IsNil() { // the year can only be when it aired
			aired = int(q.year)
		}
		misfit := seasonMisfit(content, episodes)
		// TMDB may not know a season or air date yet, and some entries are empty.
		if !seasonsKnown(content) || !onAirAt(details, aired, q.airDate) {
			misfit = seasonsMissing
		}
		// Only the show's own exact title outweighs a season it lacks, and not a
		// distant year as well. A guessed title does so only with its country, and
		// one that has another reading without the country does not.
		if misfit > 0 && q.exactOnly && q.country == "" ||
			misfit >= seasonsMissing && (q.countryOnly || c.alias || c.levDist > 0 || c.penalty >= distantYearPenalty) {
			continue
		}
		c.penalty += misfit
		c.unlisted = details.ExternalIDs.TVDBID == 0
		c.voteCount = details.VoteCount // stored votes can date from the premiere
		contents[i], kept = content, append(kept, c)
		airings[i] = airing{
			possible:    onAirThen && c.levDist == 0,
			proven:      c.levDist == 0 && misfit < seasonsMissing && airedAt(details, air, q.airDate),
			inYear:      onAir(details, air),
			endedInYear: endedIn(details, air),
		}
		ran = ran || details.FirstAirDate+details.LastAirDate != "" && onAirAt(details, aired, q.airDate)
		sort.Slice(kept, func(i, j int) bool { return betterScoredCandidate(kept[i], kept[j]) })
	}
	switch {
	case slices.ContainsFunc(kept, proven):
		kept = slices.DeleteFunc(kept, func(c scoredMatchCandidate) bool { return !airings[c.idx].possible })
		// Proof for a third show cannot justify replacing the local answer.
		if q.likely != nil && !proven(kept[0]) {
			return q.keepLikely(classification.ErrUnmatched)
		}
	case q.airDate.IsValid() && !q.countryOnly:
		// The last air date may lag behind, which matters to no other show.
		if len(kept) == 1 && fits == 1 && airings[kept[0].idx].inYear {
			return contents[kept[0].idx], nil
		}
		return model.Content{}, classification.ErrUnmatched
	case skippedFuture && air > 0:
		return q.keepLikely(classification.ErrUnmatched)
	case q.likely != nil:
		return q.keepLikely(classification.ErrUnmatched)
	}
	// TMDB deletes sports events and other entries that releases, and the ids
	// stored with them, still refer to. A namesake that is only planned, or was
	// not on air at the time, does not take their place.
	if len(kept) == 0 || len(deleted) > 0 && !ran {
		if len(deleted) == 0 || slices.ContainsFunc(deleted[1:], func(rival scoredMatchCandidate) bool {
			return tooClose(tv, deleted[0], rival, q.yearKnown()) && !sameShow(contents[deleted[0].idx], contents[rival.idx])
		}) {
			return model.Content{}, classification.ErrUnmatched
		}
		return contents[deleted[0].idx], nil
	}
	if checkTies && ambiguousTop(tv, kept, q.yearKnown()) {
		tie := &AmbiguousTitleError{}
		for _, c := range kept {
			tie.tied = append(tie.tied, contents[c.idx])
		}
		return model.Content{}, tie
	}
	return best(kept[0].idx)
}

// sameShow reports whether two entries have the same IMDb or TVDB ID. A deleted
// show is often added to TMDB again, and deleted again.
func sameShow(a, b model.Content) bool {
	return slices.ContainsFunc(a.Attributes, func(x model.ContentAttribute) bool {
		return x.Key == "id" && (x.Source == model.SourceImdb || x.Source == model.SourceTvdb) &&
			slices.ContainsFunc(b.Attributes, func(y model.ContentAttribute) bool {
				return x.Source == y.Source && x.Key == y.Key && x.Value == y.Value
			})
	})
}

// onAir reports whether a show ran in the given year. Zero means unknown. A
// show without any air date is only planned, or its entry is a stub.
func onAir(d tmdb.TvDetailsResponse, year int) bool {
	first, last := yearFromDateString(d.FirstAirDate), yearFromDateString(d.LastAirDate)
	return year == 0 || first+last > 0 && first <= year && (d.InProduction || last == 0 || last >= year)
}

// stands reports whether the title and year in a release name let a match stand.
// The year may be any air date of a show, but then the show's own title must be
// word for word, except for a leading "The". A guessed title (exactOnly) must be
// exact, and if it is a single word, so must the year of a film.
func (c scoredMatchCandidate) stands(ct model.ContentType, title string, exactOnly bool) bool {
	tv := ct == model.ContentTypeTvShow
	if exactOnly && (c.levDist > 0 || !tv && c.penalty > 0 && !strings.Contains(title, " ")) {
		return false
	}
	return c.penalty <= 1 || tv && c.penalty < incompatibleYearPenalty && c.levDist == 0 && !c.alias && c.sameWords
}

// The lead a match needs over a namesake, in scoredMatchCandidate.score points.
// Measured on 2,059 release names that carry their catalogue id and 2,993 shows
// that have namesakes: a year that fits leaves only true ties, and without one a
// smaller lead is often wrong.
const (
	leadWithYear   = 0.3
	leadSeriesOnly = 1.0
	leadFilmOnly   = 1.5
)

func tooClose(ct model.ContentType, top, rival scoredMatchCandidate, yearKnown bool) bool {
	if rival.penalty >= incompatibleYearPenalty && top.penalty < incompatibleYearPenalty {
		return false
	}
	// An established title beats namesakes hardly anyone has voted on.
	if top.voteCount >= 100 && rival.voteCount <= 10 && top.penalty <= rival.penalty {
		return false
	}
	if top.levDist > 0 || rival.levDist > 0 {
		return top.levDist == rival.levDist && top.penalty == rival.penalty && top.preferLang == rival.preferLang
	}
	lead := leadFilmOnly
	switch {
	case yearKnown && top.penalty <= 1:
		lead = leadWithYear
	case ct == model.ContentTypeTvShow:
		lead = leadSeriesOnly
	}
	return top.score()-rival.score() < lead
}

// ambiguousTop reports whether any rival is too close to the best match.
func ambiguousTop(ct model.ContentType, scores []scoredMatchCandidate, yearKnown bool) bool {
	return slices.ContainsFunc(scores[1:], func(rival scoredMatchCandidate) bool {
		return tooClose(ct, scores[0], rival, yearKnown)
	})
}
