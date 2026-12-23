// Package gamescatalog provides bounded, SSRF-hardened canonical game catalog
// clients (IGDB and Steam) and offline No-Intro / Redump Logiqx DAT lookup
// indexes for Stage 2 game_rom and game_pc catalog mapping.
package gamescatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

// ErrNotFound indicates the catalog backend has no matching canonical game record.
var ErrNotFound = errors.New("gamescatalog: not found")

const (
	DefaultIGDBBaseURL  = "https://api.igdb.com/v4"
	DefaultSteamBaseURL = "https://store.steampowered.com"
	maxResponseBytes    = 1 << 20 // 1 MiB response safety cap
	maxRedirects        = 3
	defaultTimeout      = 8 * time.Second
	defaultMinGap       = 250 * time.Millisecond // <= 4 req/s bound (matches IGDB policy)
)

// GameRecord represents a canonical game record returned by an offline DAT/index
// or opt-in IGDB/Steam catalog client.
type GameRecord struct {
	Source      string   // "igdb", "steam", "nointro", "redump"
	ID          string   // canonical source identifier
	Title       string
	AltTitles   []string
	ReleaseYear int
	Platforms   []string // normalized parsers.GamePlatform* codes
	TitleIDs    []string // optional console TitleIDs / serials
	IGDBID      string
	SteamAppID  string
	Summary     string
	Adult       bool
	// DATVerified MUST ONLY be true when verified by full payload decode +
	// cryptographic hash (SHA-1/MD5/CRC32) match against a No-Intro/Redump DAT.
	// Filename/title lookups MUST always leave DATVerified false.
	DATVerified bool
	DATSource   string
	DATSHA1     string
	DATCRC32    string
	Popularity  float32
	RatingCount uint
}

// CatalogIndex abstracts offline/local game catalog and DAT indexes consulted
// before any opt-in live HTTP lookups.
type CatalogIndex interface {
	LookupByID(ctx context.Context, source, id string) (GameRecord, error)
	LookupByTitleID(ctx context.Context, platform, titleID string) (GameRecord, error)
	Search(ctx context.Context, title, platform string, year int) ([]GameRecord, error)
}

// Client abstracts opt-in live game metadata lookups (IGDB / Steam).
type Client interface {
	LookupByID(ctx context.Context, id string) (GameRecord, error)
	Search(ctx context.Context, title, platform string, year int) ([]GameRecord, error)
}

// igdbPlatformToCanonical maps IGDB numeric platform IDs to canonical platform codes.
var igdbPlatformToCanonical = map[int]string{
	130: parsers.GamePlatformSwitch,
	41:  parsers.GamePlatformWiiU,
	167: parsers.GamePlatformPS5,
	48:  parsers.GamePlatformPS4,
	9:   parsers.GamePlatformPS3,
	8:   parsers.GamePlatformPS2,
	7:   parsers.GamePlatformPS1,
	38:  parsers.GamePlatformPSP,
	37:  parsers.GamePlatform3DS,
	20:  parsers.GamePlatformNDS,
	5:   parsers.GamePlatformWii,
	21:  parsers.GamePlatformGameCube,
	24:  parsers.GamePlatformGBA,
	22:  parsers.GamePlatformGBC,
	33:  parsers.GamePlatformGB,
	18:  parsers.GamePlatformNES,
	19:  parsers.GamePlatformSNES,
	4:   parsers.GamePlatformN64,
	23:  parsers.GamePlatformDreamcast,
	11:  parsers.GamePlatformXbox,
	12:  parsers.GamePlatformXbox360,
	49:  parsers.GamePlatformXboxOne,
	169: parsers.GamePlatformXboxSeries,
	6:   parsers.GamePlatformPC,
}

const maxSearchTitleRunes = 256

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(r[:maxRunes]))
}

func validateBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("gamescatalog: invalid base URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("gamescatalog: base URL must be a plain http(s) origin")
	}
	u.Scheme = scheme
	return u, nil
}

func checkSameOriginRedirect(base *url.URL, req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return errors.New("gamescatalog: too many redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("gamescatalog: invalid redirect target")
	}
	if !strings.EqualFold(req.URL.Scheme, base.Scheme) || !strings.EqualFold(req.URL.Host, base.Host) || req.URL.User != nil {
		return errors.New("gamescatalog: refusing cross-origin or scheme-changing redirect")
	}
	return nil
}

func wrapHTTPClient(base *url.URL, httpClient *http.Client) *http.Client {
	if httpClient == nil {
		return &http.Client{
			Timeout: defaultTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return checkSameOriginRedirect(base, req, via)
			},
		}
	}
	cloned := *httpClient
	prev := cloned.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := checkSameOriginRedirect(base, req, via); err != nil {
			return err
		}
		if prev != nil {
			return prev(req, via)
		}
		return nil
	}
	return &cloned
}

type slotLimiter struct {
	mu       sync.Mutex
	minGap   time.Duration
	nextSlot time.Time
}

func (l *slotLimiter) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	gap := l.minGap
	if gap <= 0 {
		l.mu.Unlock()
		return nil
	}
	now := time.Now()
	slot := now
	if !l.nextSlot.IsZero() && l.nextSlot.After(now) {
		slot = l.nextSlot
	}
	l.nextSlot = slot.Add(gap)
	wait := slot.Sub(now)
	l.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// IGDBClient queries IGDB v4 over HTTPS using Apicalypse with strict query
// escaping, same-origin redirect guards, 1 MiB response cap, and <= 4 req/s
// atomic slot rate limiting.
type IGDBClient struct {
	baseURL     string
	clientID    string
	accessToken string
	initErr     error
	httpClient  *http.Client
	limiter     slotLimiter
}

// NewIGDBClient constructs a bounded IGDB v4 HTTP client.
func NewIGDBClient(baseURL, clientID, accessToken string, httpClient *http.Client) *IGDBClient {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultIGDBBaseURL
	}
	parsed, err := validateBaseURL(base)
	if err != nil {
		return &IGDBClient{initErr: err}
	}
	return &IGDBClient{
		baseURL:     parsed.Scheme + "://" + parsed.Host + strings.TrimRight(parsed.Path, "/"),
		clientID:    strings.TrimSpace(clientID),
		accessToken: strings.TrimSpace(accessToken),
		httpClient:  wrapHTTPClient(parsed, httpClient),
		limiter:     slotLimiter{minGap: defaultMinGap},
	}
}

// escapeApicalypseString escapes backslashes, quotes, semicolons, and control
// characters so untrusted torrent titles can never break out of Apicalypse string literals.
func escapeApicalypseString(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || r == ';' {
			b.WriteByte(' ')
			continue
		}
		if r == '\\' || r == '"' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

type igdbGameResp struct {
	ID               int64   `json:"id"`
	Name             string  `json:"name"`
	Summary          string  `json:"summary"`
	FirstReleaseDate int64   `json:"first_release_date"`
	Platforms        []int   `json:"platforms"`
	Themes           []int   `json:"themes"`
	TotalRatingCount int     `json:"total_rating_count"`
	Rating           float64 `json:"rating"`
	Category         int     `json:"category"` // 0=main, 1=dlc, 2=expansion, 8=remake, 9=remaster, 10=expanded
	AlternativeNames []struct {
		Name string `json:"name"`
	} `json:"alternative_names"`
}

func (c *IGDBClient) postGames(ctx context.Context, body string) ([]GameRecord, error) {
	if c.initErr != nil {
		return nil, c.initErr
	}
	if err := c.limiter.wait(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/games", bytes.NewBufferString(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "text/plain")
	if c.clientID != "" {
		req.Header.Set("Client-ID", c.clientID)
	}
	if c.accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.accessToken)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gamescatalog: igdb HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxResponseBytes {
		return nil, errors.New("gamescatalog: igdb response exceeds 1 MiB bound")
	}
	var decoded []igdbGameResp
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, err
	}
	out := make([]GameRecord, 0, len(decoded))
	for _, g := range decoded {
		if g.ID <= 0 || strings.TrimSpace(g.Name) == "" {
			continue
		}
		// Skip pure DLC/bundle/mod/episode categories (1=dlc, 3=bundle, 5=mod, 6=episode, 7=season, 14=update).
		if g.Category == 1 || g.Category == 3 || g.Category == 5 || g.Category == 6 || g.Category == 7 || g.Category == 14 {
			continue
		}
		var year int
		if g.FirstReleaseDate > 0 {
			year = time.Unix(g.FirstReleaseDate, 0).UTC().Year()
		}
		plats := make([]string, 0, len(g.Platforms))
		seenPlat := make(map[string]struct{}, len(g.Platforms))
		for _, pid := range g.Platforms {
			if code, ok := igdbPlatformToCanonical[pid]; ok {
				if _, dup := seenPlat[code]; !dup {
					seenPlat[code] = struct{}{}
					plats = append(plats, code)
				}
			}
		}
		alts := make([]string, 0, len(g.AlternativeNames))
		for _, an := range g.AlternativeNames {
			if t := strings.TrimSpace(an.Name); t != "" {
				alts = append(alts, t)
			}
		}
		rc := uint(0)
		if g.TotalRatingCount > 0 {
			rc = uint(g.TotalRatingCount)
		}
		// IGDB theme 42 = Erotic.
		adult := false
		for _, tid := range g.Themes {
			if tid == 42 {
				adult = true
				break
			}
		}
		idStr := strconv.FormatInt(g.ID, 10)
		out = append(out, GameRecord{
			Source:      model.SourceIGDB,
			ID:          idStr,
			IGDBID:      idStr,
			Title:       strings.TrimSpace(g.Name),
			AltTitles:   alts,
			ReleaseYear: year,
			Platforms:   plats,
			Summary:     strings.TrimSpace(g.Summary),
			Adult:       adult,
			RatingCount: rc,
			Popularity:  float32(g.Rating),
			DATVerified: false, // Live metadata lookups are NEVER cryptographic DAT proofs.
		})
	}
	return out, nil
}

// LookupByID fetches a canonical IGDB game by numeric ID.
func (c *IGDBClient) LookupByID(ctx context.Context, id string) (GameRecord, error) {
	numID, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64)
	if err != nil || numID <= 0 {
		return GameRecord{}, ErrNotFound
	}
	q := fmt.Sprintf(
		"fields id,name,summary,first_release_date,platforms,themes,total_rating_count,rating,category,alternative_names.name; where id = %d; limit 1;",
		numID,
	)
	recs, err := c.postGames(ctx, q)
	if err != nil {
		return GameRecord{}, err
	}
	if len(recs) == 0 {
		return GameRecord{}, ErrNotFound
	}
	return recs[0], nil
}

// Search queries IGDB for canonical games matching title (optionally scoped by platform).
func (c *IGDBClient) Search(ctx context.Context, title, platform string, _ int) ([]GameRecord, error) {
	escaped := escapeApicalypseString(truncateRunes(title, maxSearchTitleRunes))
	if escaped == "" {
		return nil, nil
	}
	q := fmt.Sprintf(
		`search "%s"; fields id,name,summary,first_release_date,platforms,themes,total_rating_count,rating,category,alternative_names.name; limit 10;`,
		escaped,
	)
	_ = platform // Platform disambiguation runs cleanly in GameCatalogMapper scoring.
	return c.postGames(ctx, q)
}

// SteamClient provides bounded, SSRF-safe Steam Store AppDetails & Search lookups
// for PC game catalog matching.
type SteamClient struct {
	baseURL    string
	initErr    error
	httpClient *http.Client
	limiter    slotLimiter
}

// NewSteamClient constructs a bounded Steam Store HTTP client.
func NewSteamClient(baseURL string, httpClient *http.Client) *SteamClient {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultSteamBaseURL
	}
	parsed, err := validateBaseURL(base)
	if err != nil {
		return &SteamClient{initErr: err}
	}
	return &SteamClient{
		baseURL:    parsed.Scheme + "://" + parsed.Host + strings.TrimRight(parsed.Path, "/"),
		httpClient: wrapHTTPClient(parsed, httpClient),
		limiter:    slotLimiter{minGap: defaultMinGap},
	}
}

func (c *SteamClient) getJSON(ctx context.Context, endpoint string, out any) error {
	if c.initErr != nil {
		return c.initErr
	}
	if err := c.limiter.wait(ctx); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gamescatalog: steam HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxResponseBytes {
		return errors.New("gamescatalog: steam response exceeds 1 MiB bound")
	}
	return json.Unmarshal(raw, out)
}

// LookupByID resolves a numeric Steam AppID via /api/appdetails.
func (c *SteamClient) LookupByID(ctx context.Context, id string) (GameRecord, error) {
	numID, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64)
	if err != nil || numID <= 0 {
		return GameRecord{}, ErrNotFound
	}
	idStr := strconv.FormatInt(numID, 10)
	var envelope map[string]struct {
		Success bool `json:"success"`
		Data    struct {
			Type        string `json:"type"`
			Name        string `json:"name"`
			ShortDesc   string `json:"short_description"`
			ReleaseDate struct {
				Date string `json:"date"`
			} `json:"release_date"`
			ContentDescriptors struct {
				IDs []int `json:"ids"`
			} `json:"content_descriptors"`
		} `json:"data"`
	}
	endpoint := c.baseURL + "/api/appdetails?appids=" + url.QueryEscape(idStr) + "&l=english"
	if err := c.getJSON(ctx, endpoint, &envelope); err != nil {
		return GameRecord{}, err
	}
	entry, ok := envelope[idStr]
	if !ok || !entry.Success || strings.TrimSpace(entry.Data.Name) == "" {
		return GameRecord{}, ErrNotFound
	}
	if strings.ToLower(strings.TrimSpace(entry.Data.Type)) != "game" {
		return GameRecord{}, ErrNotFound
	}
	// Steam content descriptor 3 = Adult Only Sexual Content.
	adult := false
	for _, cid := range entry.Data.ContentDescriptors.IDs {
		if cid == 3 {
			adult = true
			break
		}
	}
	return GameRecord{
		Source:      model.SourceSteam,
		ID:          idStr,
		SteamAppID:  idStr,
		Title:       strings.TrimSpace(entry.Data.Name),
		ReleaseYear: extractYearFromDateString(entry.Data.ReleaseDate.Date),
		Platforms:   []string{parsers.GamePlatformPC},
		Summary:     strings.TrimSpace(entry.Data.ShortDesc),
		Adult:       adult,
		DATVerified: false,
	}, nil
}

// Search queries Steam Store search for PC game candidates matching title.
func (c *SteamClient) Search(ctx context.Context, title, platform string, _ int) ([]GameRecord, error) {
	if platform != "" && parsers.CanonicalGamePlatform(platform) != parsers.GamePlatformPC {
		return nil, nil
	}
	term := truncateRunes(title, maxSearchTitleRunes)
	if term == "" {
		return nil, nil
	}
	var res struct {
		Items []struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"items"`
	}
	endpoint := c.baseURL + "/api/storesearch/?term=" + url.QueryEscape(term) + "&l=english&cc=US"
	if err := c.getJSON(ctx, endpoint, &res); err != nil {
		return nil, err
	}
	out := make([]GameRecord, 0, len(res.Items))
	for _, it := range res.Items {
		if it.ID <= 0 || strings.TrimSpace(it.Name) == "" {
			continue
		}
		if it.Type != "" && !strings.EqualFold(it.Type, "app") && !strings.EqualFold(it.Type, "game") {
			continue
		}
		idStr := strconv.FormatInt(it.ID, 10)
		out = append(out, GameRecord{
			Source:      model.SourceSteam,
			ID:          idStr,
			SteamAppID:  idStr,
			Title:       strings.TrimSpace(it.Name),
			Platforms:   []string{parsers.GamePlatformPC},
			DATVerified: false,
		})
	}
	return out, nil
}

func extractYearFromDateString(raw string) int {
	for i := 0; i+4 <= len(raw); i++ {
		sub := raw[i : i+4]
		if sub[0] != '1' && sub[0] != '2' {
			continue
		}
		y, err := strconv.Atoi(sub)
		if err == nil && y >= 1972 && y <= 2035 {
			return y
		}
	}
	return 0
}
