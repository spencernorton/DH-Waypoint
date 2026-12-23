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
	"github.com/spencernorton/DH-Waypoint/internal/gamescatalog"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"golang.org/x/text/unicode/norm"
)

// GameCatalogMapper resolves Stage 2 console ROM (game_rom) and origin-pinned
// PC game (game_pc) candidates to canonical IGDB, Steam, No-Intro, or Redump
// catalog records with strict precision and abstention:
//   - Bundle / multi-ROM fullset & standalone Update/DLC/OST rejection before Pass 0.
//   - Pass 0: Exact external ID (IGDB / Steam) or console TitleID lookup
//     (Local PG -> optional OfflineIndex -> opt-in IGDB / Steam).
//   - Pass 1: High-precision Title + Platform + Year matching with strict
//     numeric/sequel parity, short-token exactness, platform compatibility,
//     short-title guard, and runner-up margin abstention.
//
// Per-torrent platform, region, TitleID, and format are attached via
// ReleaseAttributes so cross-platform canonical games never overwrite sibling
// platform releases. DATVerified is ALWAYS false on metadata-only mapping and
// is NEVER stored on shared canonical content_attributes.
type GameCatalogMapper struct {
	Local           classifier.LocalSearch
	OfflineIndex    gamescatalog.CatalogIndex
	IGDB            gamescatalog.Client
	Steam           gamescatalog.Client
	AllowLiveLookup bool

	cacheMu   sync.Mutex
	cache     map[string]cachedMapEntry
	inflight  map[string]*inflightMapCall
	cacheHits int64
}

var (
	gameNumberRe         = regexp.MustCompile(`(?i)\b(?:\d{1,4}|(?:i{2,3}|iv|v|vi{1,3}|ix|x|xi{1,3}|xiv|xv|xvi|xvii|xviii|xix|xx))\b`)
	gameMultiDiscSuffix  = regexp.MustCompile(`(?i)[\s._(\[-]+(?:disc|disk|cd|dvd|side)[\s._-]*[a-z0-9]+[\s._)\]-]*`)
	gameSwitchBaseUpdate = regexp.MustCompile(`(?i)[\[\(]\s*(?:base|upd|update|dlc|v\d+)\s*[\]\)]`)
	gameSpacesRe         = regexp.MustCompile(`\s+`)
)

// Map resolves a game MapCandidate to a canonical model.Content row plus
// per-torrent game ReleaseAttributes.
func (m *GameCatalogMapper) Map(ctx context.Context, cand MapCandidate) (MappedResult, error) {
	if cand.ContentType != model.ContentTypeGame {
		return MappedResult{}, classification.ErrUnmatched
	}

	info := parsers.ParseGame(cand.Torrent.Name, cand.Torrent.Files)
	// Fallback to processor-extracted title/year only when deterministic parser
	// could not recover a title.
	if info.Title == "" && cand.ProcessorResult.Proposal != nil && cand.ProcessorResult.Proposal.Extraction != nil {
		if extTitle := strings.TrimSpace(cand.ProcessorResult.Proposal.Extraction.Title); extTitle != "" {
			info.Title = extTitle
		}
		if info.Year.IsNil() && cand.ProcessorResult.Proposal.Extraction.Year >= 1972 && cand.ProcessorResult.Proposal.Extraction.Year <= 2035 {
			info.Year = model.Year(cand.ProcessorResult.Proposal.Extraction.Year)
		}
	}

	// Reject ROM packs, multi-ROM collections, and standalone update/DLC/OST releases.
	if info.IsBundleOrPack || info.IsStandaloneDLCOrUpdate || hasMultiDistinctROMFiles(cand.Torrent.Files) {
		return MappedResult{}, classification.ErrUnmatched
	}

	// Pass 0: Exact external ID (IGDB / Steam) or console TitleID lookup.
	if info.IGDBID != "" || info.SteamAppID != "" || (info.TitleID != "" && info.Platform != "") {
		cacheKey := "gameid:" + info.IGDBID + "|" + info.SteamAppID + "|" + info.Platform + "|" + info.TitleID
		content, strategy, err := m.lookupCached(ctx, cacheKey, func(callCtx context.Context) (model.Content, string, error) {
			return m.resolveByExactID(callCtx, info)
		})
		if err == nil && content.ID != "" {
			return MappedResult{
				Content:    content,
				Attributes: buildGameAttributes(cand.Torrent.Name, content, info),
				Strategy:   strategy,
			}, nil
		}
		if err != nil && !errors.Is(err, classification.ErrUnmatched) {
			return MappedResult{}, err
		}
	}

	// Pass 1: High-precision Title + Platform + Year matching with strict abstention.
	queryTitle := strings.TrimSpace(info.Title)
	if queryTitle == "" {
		return MappedResult{}, classification.ErrUnmatched
	}
	normTitle := normalizeGameTitle(queryTitle)
	if normTitle == "" {
		return MappedResult{}, classification.ErrUnmatched
	}
	// Very short or single-word titles require platform or year context.
	if info.Platform == "" && info.Year.IsNil() && !canMatchGameWithoutContext(normTitle) {
		return MappedResult{}, classification.ErrUnmatched
	}

	cacheKey := "game:" + normTitle + "|" + info.Platform + "|" + strconv.Itoa(int(info.Year))
	content, strategy, err := m.lookupCached(ctx, cacheKey, func(callCtx context.Context) (model.Content, string, error) {
		return m.resolveByTitlePlatform(callCtx, info)
	})
	if err != nil {
		return MappedResult{}, err
	}
	if content.ID == "" {
		return MappedResult{}, classification.ErrUnmatched
	}

	return MappedResult{
		Content:    content,
		Attributes: buildGameAttributes(cand.Torrent.Name, content, info),
		Strategy:   strategy,
	}, nil
}

// hasMultiDistinctROMFiles rejects multi-game ROM packs (2+ console ROM files
// across distinct console platforms, distinct Switch base application IDs, or
// distinct normalized game titles — including mixed TitleID + untitled packs)
// while permitting multi-disc sets ("Disc 1.chd" + "Disc 2.chd") and Switch
// Base (`..000`) + Update (`..800`) + DLC (`+0x1000|idx`) packs sharing the
// same masked 13-bit base application ID (`tid & ^uint64(0x1FFF)`).
func hasMultiDistinctROMFiles(files []model.TorrentFile) bool {
	if len(files) < 2 {
		return false
	}
	platforms := make(map[string]struct{})
	switchBaseIDs := make(map[uint64]struct{})
	switchNormTitles := make(map[string]struct{})
	nonSwitchNormTitles := make(map[string]struct{})
	romCount := 0

	for _, f := range files {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(f.Path)), ".")
		if !processors.IsGameROMExt(ext) {
			continue
		}
		romCount++
		base := filepath.Base(f.Path)
		parsed := parsers.ParseGame(base, nil)
		if parsed.Platform != "" {
			platforms[parsed.Platform] = struct{}{}
			if len(platforms) > 1 {
				return true
			}
		}

		t := gameMultiDiscSuffix.ReplaceAllString(parsed.Title, " ")
		t = gameSwitchBaseUpdate.ReplaceAllString(t, " ")
		nt := normalizeGameTitle(t)

		if baseID, _, ok := parsers.SwitchBaseTitleID(parsed.TitleID); ok {
			switchBaseIDs[baseID] = struct{}{}
			if len(switchBaseIDs) > 1 {
				return true
			}
			if nt != "" {
				switchNormTitles[nt] = struct{}{}
			}
			continue
		}
		if nt != "" {
			nonSwitchNormTitles[nt] = struct{}{}
			if len(nonSwitchNormTitles) > 1 {
				return true
			}
		}
	}

	// Detect mixed packs where one file has a Switch TitleID and another ROM
	// lacks a TitleID and carries a different game title (or an untitled extra ROM).
	if len(switchBaseIDs) > 0 && len(nonSwitchNormTitles) > 0 {
		for nt := range nonSwitchNormTitles {
			if _, same := switchNormTitles[nt]; !same {
				return true
			}
		}
	}

	// Guard against giant untitled multi-ROM archives (e.g., 6+ numbered ROMs).
	return romCount >= 6 && len(switchBaseIDs) == 0 && len(nonSwitchNormTitles) == 0
}

func canMatchGameWithoutContext(normTitle string) bool {
	words := strings.Fields(normTitle)
	return len(words) >= 2 && len(normTitle) >= 10
}

func (m *GameCatalogMapper) resolveByExactID(ctx context.Context, info parsers.GameInfo) (model.Content, string, error) {
	if m.Local != nil {
		if info.IGDBID != "" {
			c, err := m.Local.ContentByID(ctx, model.ContentRef{Type: model.ContentTypeGame, Source: model.SourceIGDB, ID: info.IGDBID})
			if err == nil && c.ID != "" && contentCompatibleWithPlatform(c, info.Platform) {
				return m.enrichLocalGameContent(c, info), "game_id_local", nil
			}
			if err != nil && !errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
		}
		if info.SteamAppID != "" && (info.Platform == "" || info.Platform == parsers.GamePlatformPC) {
			c, err := m.Local.ContentByID(ctx, model.ContentRef{Type: model.ContentTypeGame, Source: model.SourceSteam, ID: info.SteamAppID})
			if err == nil && c.ID != "" && contentCompatibleWithPlatform(c, info.Platform) {
				return m.enrichLocalGameContent(c, info), "game_id_local", nil
			}
			if err != nil && !errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
		}
	}

	if m.OfflineIndex != nil {
		if info.TitleID != "" && info.Platform != "" {
			rec, err := m.OfflineIndex.LookupByTitleID(ctx, info.Platform, info.TitleID)
			if err == nil && rec.ID != "" && recordCompatibleWithPlatform(rec, info.Platform) {
				return m.recordToContent(ctx, rec, info), "game_titleid_offline", nil
			}
			if err != nil && !errors.Is(err, gamescatalog.ErrNotFound) {
				return model.Content{}, "", err
			}
		}
		if info.IGDBID != "" {
			rec, err := m.OfflineIndex.LookupByID(ctx, model.SourceIGDB, info.IGDBID)
			if err == nil && rec.ID != "" && recordCompatibleWithPlatform(rec, info.Platform) {
				return m.recordToContent(ctx, rec, info), "game_id_offline", nil
			}
			if err != nil && !errors.Is(err, gamescatalog.ErrNotFound) {
				return model.Content{}, "", err
			}
		}
		if info.SteamAppID != "" && (info.Platform == "" || info.Platform == parsers.GamePlatformPC) {
			rec, err := m.OfflineIndex.LookupByID(ctx, model.SourceSteam, info.SteamAppID)
			if err == nil && rec.ID != "" && recordCompatibleWithPlatform(rec, info.Platform) {
				return m.recordToContent(ctx, rec, info), "game_id_offline", nil
			}
			if err != nil && !errors.Is(err, gamescatalog.ErrNotFound) {
				return model.Content{}, "", err
			}
		}
	}

	if m.AllowLiveLookup {
		if info.IGDBID != "" && m.IGDB != nil {
			rec, err := m.IGDB.LookupByID(ctx, info.IGDBID)
			if err == nil && rec.ID != "" && recordCompatibleWithPlatform(rec, info.Platform) {
				return m.recordToContent(ctx, rec, info), "game_id_igdb", nil
			}
			if err != nil && !errors.Is(err, gamescatalog.ErrNotFound) {
				return model.Content{}, "", err
			}
		}
		if info.SteamAppID != "" && m.Steam != nil && (info.Platform == "" || info.Platform == parsers.GamePlatformPC) {
			rec, err := m.Steam.LookupByID(ctx, info.SteamAppID)
			if err == nil && rec.ID != "" && recordCompatibleWithPlatform(rec, info.Platform) {
				return m.recordToContent(ctx, rec, info), "game_id_steam", nil
			}
			if err != nil && !errors.Is(err, gamescatalog.ErrNotFound) {
				return model.Content{}, "", err
			}
		}
	}

	return model.Content{}, "", classification.ErrUnmatched
}

func (m *GameCatalogMapper) resolveByTitlePlatform(ctx context.Context, info parsers.GameInfo) (model.Content, string, error) {
	// 1. Local PG catalog lookup (yearless search so console ports / GOTY re-releases still match).
	if m.Local != nil {
		localCands, err := m.Local.ContentCandidatesBySearch(ctx, model.ContentTypeGame, info.Title, model.Year(0), 10)
		if err != nil {
			return model.Content{}, "", err
		}
		if best, ok := selectBestLocalGame(info, localCands); ok {
			return m.enrichLocalGameContent(best, info), "game_local", nil
		}
	}

	// 2. Offline DAT / catalog index.
	if m.OfflineIndex != nil {
		recs, err := m.OfflineIndex.Search(ctx, info.Title, info.Platform, int(info.Year))
		if err != nil && !errors.Is(err, gamescatalog.ErrNotFound) {
			return model.Content{}, "", err
		}
		if best, ok := selectBestGameRecord(info, recs); ok {
			return m.recordToContent(ctx, best, info), "game_offline", nil
		}
	}

	// 3. Opt-in live IGDB lookup (all platforms).
	if m.AllowLiveLookup && m.IGDB != nil {
		recs, err := m.IGDB.Search(ctx, info.Title, info.Platform, int(info.Year))
		if err != nil && !errors.Is(err, gamescatalog.ErrNotFound) {
			return model.Content{}, "", err
		}
		if best, ok := selectBestGameRecord(info, recs); ok {
			return m.recordToContent(ctx, best, info), "game_igdb", nil
		}
	}

	// 4. Opt-in live Steam lookup (PC games only).
	if m.AllowLiveLookup && m.Steam != nil && (info.Platform == "" || info.Platform == parsers.GamePlatformPC) {
		recs, err := m.Steam.Search(ctx, info.Title, info.Platform, int(info.Year))
		if err != nil && !errors.Is(err, gamescatalog.ErrNotFound) {
			return model.Content{}, "", err
		}
		if best, ok := selectBestGameRecord(info, recs); ok {
			return m.recordToContent(ctx, best, info), "game_steam", nil
		}
	}

	return model.Content{}, "", classification.ErrUnmatched
}

type scoredGame struct {
	idx    int
	score  int
	rating uint
}

func selectBestLocalGame(info parsers.GameInfo, cands []model.Content) (model.Content, bool) {
	if len(cands) == 0 {
		return model.Content{}, false
	}
	scored := make([]scoredGame, 0, len(cands))
	for i, c := range cands {
		titles := []string{c.Title}
		if c.OriginalTitle.Valid && c.OriginalTitle.String != "" {
			titles = append(titles, c.OriginalTitle.String)
		}
		var plats []string
		for _, a := range c.Attributes {
			if strings.HasPrefix(a.Key, model.AltTitleAttributePrefix) && a.Value != "" {
				titles = append(titles, a.Value)
			}
			if a.Key == "platform" || strings.HasPrefix(a.Key, "platform:") {
				if p := parsers.CanonicalGamePlatform(a.Value); p != "" {
					plats = append(plats, p)
				}
			}
		}
		sc, ok := scoreGameMatch(info, titles, plats, int(c.ReleaseYear))
		if !ok {
			continue
		}
		var rc uint
		if c.VoteCount.Valid {
			rc = c.VoteCount.Uint
		}
		scored = append(scored, scoredGame{idx: i, score: sc, rating: rc})
	}
	bestIdx, ok := pickWinningGame(scored)
	if !ok {
		return model.Content{}, false
	}
	return cands[bestIdx], true
}

func selectBestGameRecord(info parsers.GameInfo, recs []gamescatalog.GameRecord) (gamescatalog.GameRecord, bool) {
	if len(recs) == 0 {
		return gamescatalog.GameRecord{}, false
	}
	scored := make([]scoredGame, 0, len(recs))
	for i, r := range recs {
		titles := append([]string{r.Title}, r.AltTitles...)
		sc, ok := scoreGameMatch(info, titles, r.Platforms, r.ReleaseYear)
		if !ok {
			continue
		}
		scored = append(scored, scoredGame{idx: i, score: sc, rating: r.RatingCount})
	}
	bestIdx, ok := pickWinningGame(scored)
	if !ok {
		return gamescatalog.GameRecord{}, false
	}
	return recs[bestIdx], true
}

func pickWinningGame(scored []scoredGame) (int, bool) {
	if len(scored) == 0 {
		return -1, false
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].rating > scored[j].rating
	})
	best := scored[0]
	if best.score < 85 {
		return -1, false
	}
	if len(scored) > 1 {
		runner := scored[1]
		if best.score-runner.score < 12 {
			// Abstain on ambiguous namesake ties unless best overwhelmingly dominates popularity.
			if best.rating < 100 || best.rating < runner.rating*5 {
				return -1, false
			}
		}
	}
	return best.idx, true
}

func scoreGameMatch(info parsers.GameInfo, candTitles []string, candPlatforms []string, candYear int) (int, bool) {
	qNorm := normalizeGameTitle(info.Title)
	if qNorm == "" {
		return 0, false
	}
	qNumNorm := canonicalizeGameTitleNumerals(qNorm)
	qWords := strings.Fields(qNumNorm)

	bestTitleScore := -1
	for _, ct := range candTitles {
		cNorm := normalizeGameTitle(ct)
		if cNorm == "" {
			continue
		}
		// Enforce strict numeric/sequel parity ("Mario Kart 8" != "Mario Kart 7",
		// "Final Fantasy XV" != "Final Fantasy XVI", "Grand Theft Auto 5" == "Grand Theft Auto V").
		if !gameNumericTokensCompatible(qNorm, cNorm) {
			continue
		}
		cNumNorm := canonicalizeGameTitleNumerals(cNorm)
		if qNumNorm == cNumNorm {
			bestTitleScore = 100
			break
		}
		// Allow minor typo tolerance ONLY when word counts match AND every short
		// token (<= 2 chars, e.g. "x", "y", "z", "hd", "dx") matches identically
		// at the same position, preventing "Pokemon X" -> "Pokemon Y" or suffix drops.
		cWords := strings.Fields(cNumNorm)
		if !gameShortTokensMatch(qWords, cWords) {
			continue
		}
		maxDist := 1
		if len(qNumNorm) >= 14 && len(cNumNorm) >= 14 {
			maxDist = 2
		}
		if dist := boundedLevenshtein(qNumNorm, cNumNorm, maxDist); dist >= 0 && dist*6 <= min(len(qNumNorm), len(cNumNorm)) {
			sc := 92 - dist*4
			if sc > bestTitleScore {
				bestTitleScore = sc
			}
		}
	}
	if bestTitleScore < 0 {
		return 0, false
	}

	// Platform compatibility check.
	platAdj := 0
	if info.Platform != "" && len(candPlatforms) > 0 {
		matchedPlat := false
		for _, p := range candPlatforms {
			if parsers.CanonicalGamePlatform(p) == info.Platform {
				matchedPlat = true
				break
			}
		}
		if !matchedPlat {
			// Disjoint console platform mismatch fails closed so a Switch ROM
			// never attaches to a PS2/PC-only namesake.
			return 0, false
		}
		platAdj = 10
	} else if info.Platform != "" {
		// Candidate has unknown platforms; require exact title match.
		if bestTitleScore < 100 {
			return 0, false
		}
	}

	// Release year consistency check (ports/re-releases may trail original release
	// by several years, but a torrent year earlier than the game's release by >2y
	// signals a different game/namesake).
	yearAdj := 0
	if !info.Year.IsNil() && candYear > 0 {
		diff := int(info.Year) - candYear
		switch {
		case diff == 0:
			yearAdj = 8
		case diff == -1 || diff == 1:
			yearAdj = 4
		case diff > 1 && diff <= 12:
			yearAdj = 0 // later console port / remaster / repack year
		default:
			return 0, false
		}
	}

	return bestTitleScore + platAdj + yearAdj, true
}

func gameShortTokensMatch(a, b []string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for i := range a {
		if len(a[i]) <= 2 || len(b[i]) <= 2 {
			if a[i] != b[i] {
				return false
			}
		}
	}
	return true
}

func canonicalizeGameTitleNumerals(normTitle string) string {
	fields := strings.Fields(normTitle)
	for i, tok := range fields {
		if gameNumberRe.MatchString(tok) && len(gameNumberRe.FindString(tok)) == len(tok) {
			fields[i] = normalizeGameNumeral(tok)
		}
	}
	return strings.Join(fields, " ")
}

func gameNumericTokensCompatible(a, b string) bool {
	na := extractGameNumberTokens(a)
	nb := extractGameNumberTokens(b)
	return slices.Equal(na, nb)
}

func extractGameNumberTokens(s string) []string {
	matches := gameNumberRe.FindAllString(strings.ToLower(s), -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, normalizeGameNumeral(m))
	}
	return out
}

func normalizeGameNumeral(tok string) string {
	switch strings.ToLower(tok) {
	case "ii":
		return "2"
	case "iii":
		return "3"
	case "iv":
		return "4"
	case "v":
		return "5"
	case "vi":
		return "6"
	case "vii":
		return "7"
	case "viii":
		return "8"
	case "ix":
		return "9"
	case "x":
		return "10"
	case "xi":
		return "11"
	case "xii":
		return "12"
	case "xiii":
		return "13"
	case "xiv":
		return "14"
	case "xv":
		return "15"
	case "xvi":
		return "16"
	case "xvii":
		return "17"
	case "xviii":
		return "18"
	case "xix":
		return "19"
	case "xx":
		return "20"
	default:
		if n, err := strconv.Atoi(tok); err == nil {
			return strconv.Itoa(n)
		}
		return tok
	}
}

func normalizeGameTitle(raw string) string {
	s := norm.NFKD.String(strings.ToLower(strings.TrimSpace(raw)))
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		// Strip apostrophes without inserting spaces so "Demon's Souls" == "Demons Souls".
		if r == '\'' || r == '\u2019' || r == '\u2018' {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else if r == '&' {
			b.WriteString(" and ")
		} else {
			b.WriteByte(' ')
		}
	}
	clean := gameSpacesRe.ReplaceAllString(strings.TrimSpace(b.String()), " ")
	// Strip leading English article "the " only when multiple words remain.
	if strings.HasPrefix(clean, "the ") && len(clean) > 6 {
		clean = strings.TrimSpace(clean[4:])
	}
	return clean
}

func contentCompatibleWithPlatform(c model.Content, platform string) bool {
	if platform == "" {
		return true
	}
	var plats []string
	for _, a := range c.Attributes {
		if a.Key == "platform" || strings.HasPrefix(a.Key, "platform:") {
			if p := parsers.CanonicalGamePlatform(a.Value); p != "" {
				plats = append(plats, p)
			}
		}
	}
	if len(plats) == 0 {
		return true
	}
	return slices.Contains(plats, platform)
}

func recordCompatibleWithPlatform(rec gamescatalog.GameRecord, platform string) bool {
	if platform == "" || len(rec.Platforms) == 0 {
		return true
	}
	for _, p := range rec.Platforms {
		if parsers.CanonicalGamePlatform(p) == platform {
			return true
		}
	}
	return false
}

func (m *GameCatalogMapper) enrichLocalGameContent(existing model.Content, info parsers.GameInfo) model.Content {
	// Add platform:<code > attribute only if missing, preserving created_at & all curated fields.
	if info.Platform == "" {
		return existing
	}
	hasPlat := false
	for _, a := range existing.Attributes {
		if (a.Key == "platform:"+info.Platform || a.Key == "platform") && parsers.CanonicalGamePlatform(a.Value) == info.Platform {
			hasPlat = true
			break
		}
	}
	if hasPlat {
		return existing
	}
	merged := existing
	merged.Attributes = append(append([]model.ContentAttribute(nil), existing.Attributes...), model.ContentAttribute{
		ContentType:   existing.Type,
		ContentSource: existing.Source,
		ContentID:     existing.ID,
		Source:        existing.Source,
		Key:           "platform:" + info.Platform,
		Value:         info.Platform,
	})
	merged.CreatedAt = time.Time{} // trigger commit_pg upsert of new attribute while preserving DB created_at
	merged.UpdateTsv()
	return merged
}

func (m *GameCatalogMapper) recordToContent(ctx context.Context, rec gamescatalog.GameRecord, info parsers.GameInfo) model.Content {
	c := model.Content{
		Type:   model.ContentTypeGame,
		Source: rec.Source,
		ID:     rec.ID,
		Title:  strings.TrimSpace(rec.Title),
	}
	if rec.ReleaseYear >= 1972 && rec.ReleaseYear <= 2035 {
		c.ReleaseYear = model.Year(rec.ReleaseYear)
	}
	if rec.Summary != "" {
		c.Overview = model.NewNullString(rec.Summary)
	}
	if rec.Adult {
		c.Adult = model.NewNullBool(true)
	}
	if rec.Popularity > 0 {
		c.Popularity = model.NewNullFloat32(rec.Popularity)
	}
	if rec.RatingCount > 0 {
		c.VoteCount = model.NewNullUint(rec.RatingCount)
	}

	seenAttr := make(map[string]struct{})
	addAttr := func(attrSrc, key, val string) {
		val = strings.TrimSpace(val)
		if val == "" || key == "" {
			return
		}
		dedup := attrSrc + "|" + key
		if _, dup := seenAttr[dedup]; dup {
			return
		}
		seenAttr[dedup] = struct{}{}
		c.Attributes = append(c.Attributes, model.ContentAttribute{
			ContentType:   model.ContentTypeGame,
			ContentSource: c.Source,
			ContentID:     c.ID,
			Source:        attrSrc,
			Key:           key,
			Value:         val,
		})
	}

	if rec.IGDBID != "" && c.Source != model.SourceIGDB {
		addAttr(model.SourceIGDB, "id", rec.IGDBID)
	}
	if rec.SteamAppID != "" && c.Source != model.SourceSteam {
		addAttr(model.SourceSteam, "id", rec.SteamAppID)
	}
	for _, p := range rec.Platforms {
		if cp := parsers.CanonicalGamePlatform(p); cp != "" {
			addAttr(c.Source, "platform:"+cp, cp)
		}
	}
	if info.Platform != "" {
		addAttr(c.Source, "platform:"+info.Platform, info.Platform)
	}
	for i, tid := range rec.TitleIDs {
		tid = strings.TrimSpace(tid)
		if tid == "" {
			continue
		}
		if i == 0 {
			addAttr(c.Source, "title_id", tid)
		} else {
			addAttr(c.Source, "title_id:"+tid, tid)
		}
	}
	// NEVER persist per-torrent dat_verified on canonical content_attributes:
	// canonical content rows are shared across arbitrary uploads and editions.

	if m.Local != nil {
		if existing, err := m.Local.ContentByID(ctx, c.Ref()); err == nil && existing.ID != "" {
			return mergeExistingGameContent(existing, c)
		}
	}
	c.UpdateTsv()
	return c
}

// mergeExistingGameContent preserves ALL curated canonical fields on existing
// (Title, OriginalTitle, ReleaseDate, ReleaseYear, OriginalLanguage, Overview,
// Adult, Runtime, Popularity, VoteAverage, VoteCount, CreatedAt), filling only
// blank fields and appending missing attributes.
func mergeExistingGameContent(existing, incoming model.Content) model.Content {
	merged := existing
	changed := false

	if merged.Title == "" && incoming.Title != "" {
		merged.Title = incoming.Title
		changed = true
	}
	if (!merged.OriginalTitle.Valid || merged.OriginalTitle.String == "") && incoming.OriginalTitle.Valid && incoming.OriginalTitle.String != "" {
		merged.OriginalTitle = incoming.OriginalTitle
		changed = true
	}
	if merged.ReleaseYear.IsNil() && !incoming.ReleaseYear.IsNil() {
		merged.ReleaseYear = incoming.ReleaseYear
		changed = true
	}
	if !merged.Adult.Valid && incoming.Adult.Valid {
		merged.Adult = incoming.Adult
		changed = true
	}
	if (!merged.Overview.Valid || merged.Overview.String == "") && incoming.Overview.Valid && incoming.Overview.String != "" {
		merged.Overview = incoming.Overview
		changed = true
	}
	if (!merged.Popularity.Valid || merged.Popularity.Float32 == 0) && incoming.Popularity.Valid && incoming.Popularity.Float32 > 0 {
		merged.Popularity = incoming.Popularity
		changed = true
	}
	if (!merged.VoteCount.Valid || merged.VoteCount.Uint == 0) && incoming.VoteCount.Valid && incoming.VoteCount.Uint > 0 {
		merged.VoteCount = incoming.VoteCount
		changed = true
	}

	existingKeys := make(map[string]struct{}, len(existing.Attributes))
	combined := make([]model.ContentAttribute, 0, len(existing.Attributes)+len(incoming.Attributes))
	for _, a := range existing.Attributes {
		existingKeys[a.Source+"|"+a.Key] = struct{}{}
		combined = append(combined, a)
	}
	for _, a := range incoming.Attributes {
		k := a.Source + "|" + a.Key
		if _, exists := existingKeys[k]; !exists {
			existingKeys[k] = struct{}{}
			combined = append(combined, a)
			changed = true
		}
	}
	if !changed {
		return existing
	}
	merged.Attributes = combined
	merged.CreatedAt = time.Time{} // signal commit_pg to upsert enriched fields/attributes (DB preserves created_at)
	merged.UpdateTsv()
	return merged
}

func inferSingleContentPlatform(content model.Content) string {
	if content.Source == model.SourceSteam {
		return parsers.GamePlatformPC
	}
	var unique string
	for _, a := range content.Attributes {
		if a.Key != "platform" && !strings.HasPrefix(a.Key, "platform:") {
			continue
		}
		p := parsers.CanonicalGamePlatform(a.Value)
		if p == "" {
			continue
		}
		if unique == "" {
			unique = p
		} else if unique != p {
			return "" // multi-platform canonical entry: do not guess
		}
	}
	return unique
}

func buildGameAttributes(torrentName string, content model.Content, info parsers.GameInfo) classification.ContentAttributes {
	attrs := classification.ContentAttributes{
		ContentType: model.NewNullContentType(model.ContentTypeGame),
		BaseTitle:   model.NewNullString(content.Title),
	}
	if info.ReleaseGroup != "" {
		attrs.ReleaseGroup = model.NewNullString(info.ReleaseGroup)
	}
	// Do NOT assign year-only model.Date{Year: info.Year}: Date.Value normalizes
	// month=0,day=0 to Nov 30 of (year-1). Canonical year lives in content.ReleaseYear.
	platform := info.Platform
	if platform == "" {
		platform = inferSingleContentPlatform(content)
	}
	// Metadata-only catalog mapping MUST NEVER assert DATVerified=true;
	// cryptographic DAT verification requires full payload decode bound to info_hash.
	attrs.ReleaseAttributes = model.NewGameReleaseAttributes(
		torrentName,
		platform,
		parsers.GamePlatformLabel(platform),
		info.Region,
		info.TitleID,
		info.Format,
		false,
	)
	return attrs
}

func (m *GameCatalogMapper) lookupCached(
	ctx context.Context,
	key string,
	fn func(context.Context) (model.Content, string, error),
) (model.Content, string, error) {
	if err := ctx.Err(); err != nil {
		return model.Content{}, "", err
	}
	now := time.Now()
	m.cacheMu.Lock()
	if m.cache == nil {
		m.cache = make(map[string]cachedMapEntry, 256)
	}
	if m.inflight == nil {
		m.inflight = make(map[string]*inflightMapCall)
	}
	if e, ok := m.cache[key]; ok && now.Before(e.expiresAt) {
		m.cacheHits++
		m.cacheMu.Unlock()
		return e.content, e.strategy, e.err
	}
	if call, ok := m.inflight[key]; ok {
		m.cacheMu.Unlock()
		select {
		case <-call.done:
			return call.content, call.strategy, call.err
		case <-ctx.Done():
			return model.Content{}, "", ctx.Err()
		}
	}
	call := &inflightMapCall{done: make(chan struct{})}
	m.inflight[key] = call
	m.cacheMu.Unlock()

	go func() {
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mapSingleflightTimeout)
		defer cancel()

		var (
			content  model.Content
			strategy string
			err      error = classification.ErrUnmatched
		)
		defer func() {
			doneAt := time.Now()
			m.cacheMu.Lock()
			delete(m.inflight, key)
			if err == nil || errors.Is(err, classification.ErrUnmatched) {
				if len(m.cache) >= mapCacheMaxEntries {
					for k, v := range m.cache {
						if doneAt.After(v.expiresAt) {
							delete(m.cache, k)
						}
					}
					if len(m.cache) >= mapCacheMaxEntries {
						m.cache = make(map[string]cachedMapEntry, 256)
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
					expiresAt: doneAt.Add(ttl),
				}
			}
			call.content = content
			call.strategy = strategy
			call.err = err
			close(call.done)
			m.cacheMu.Unlock()
		}()

		content, strategy, err = fn(callCtx)
	}()

	select {
	case <-call.done:
		return call.content, call.strategy, call.err
	case <-ctx.Done():
		return model.Content{}, "", ctx.Err()
	}
}
