// Package openlibrary provides a bounded, rate-limited HTTP client for Open
// Library canonical book work and ISBN metadata lookups.
package openlibrary

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrNotFound indicates Open Library has no record for the requested ISBN or work.
var ErrNotFound = errors.New("openlibrary: not found")

const (
	DefaultBaseURL   = "https://openlibrary.org"
	maxResponseBytes = 1 << 20 // 1 MiB safety cap per response
	maxRedirects     = 3
	defaultTimeout   = 8 * time.Second
	defaultMinGap    = 250 * time.Millisecond // polite <= 4 req/s bound
)

var (
	validWorkIDRe   = regexp.MustCompile(`^OL[0-9A-Za-z]+W$`)
	validAuthorIDRe = regexp.MustCompile(`^OL[0-9A-Za-z]+A$`)
)

// Work represents a canonical Open Library book work record.
type Work struct {
	ID               string // canonical work key without "/works/" prefix, e.g. "OL893415W"
	Title            string
	Authors          []string
	FirstPublishYear int
	ISBN13           []string
	ISBN10           []string
	Languages        []string // ISO 639-2 or 639-1 codes
	EditionCount     int
	Subjects         []string
}

// Client abstracts canonical Open Library lookups so admission BookCatalogMapper
// can run against offline indexes, HTTP mocks, or live Open Library endpoints.
type Client interface {
	LookupByISBN(ctx context.Context, isbn string) (Work, error)
	Search(ctx context.Context, title, author string, year int) ([]Work, error)
}

// HTTPClient implements Client over Open Library's public JSON API with bounded
// request timeouts, response size limits, same-origin redirect guards, and
// serialized slot-based rate limiting.
type HTTPClient struct {
	baseURL    string
	baseParsed *url.URL
	initErr    error
	httpClient *http.Client
	userAgent  string

	rateMu   sync.Mutex
	minGap   time.Duration
	nextSlot time.Time
}

// NewHTTPClient creates a bounded Open Library HTTP client.
func NewHTTPClient(baseURL string, httpClient *http.Client) *HTTPClient {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	parsed, err := validateBaseURL(base)
	if err != nil {
		return &HTTPClient{initErr: err}
	}
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: defaultTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return checkSameOriginRedirect(parsed, req, via)
			},
		}
	} else {
		cloned := *httpClient
		prevCheck := cloned.CheckRedirect
		cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if err := checkSameOriginRedirect(parsed, req, via); err != nil {
				return err
			}
			if prevCheck != nil {
				return prevCheck(req, via)
			}
			return nil
		}
		httpClient = &cloned
	}
	return &HTTPClient{
		baseURL:    parsed.Scheme + "://" + parsed.Host + strings.TrimRight(parsed.Path, "/"),
		baseParsed: parsed,
		httpClient: httpClient,
		userAgent:  "DH-Waypoint/1.0 (https://github.com/spencernorton/DH-Waypoint)",
		minGap:     defaultMinGap,
	}
}

func validateBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("openlibrary: invalid base URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("openlibrary: base URL must be a plain http(s) origin")
	}
	u.Scheme = scheme
	return u, nil
}

func checkSameOriginRedirect(base *url.URL, req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return errors.New("openlibrary: too many redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("openlibrary: invalid redirect target")
	}
	if !strings.EqualFold(req.URL.Scheme, base.Scheme) || !strings.EqualFold(req.URL.Host, base.Host) || req.URL.User != nil {
		return errors.New("openlibrary: refusing cross-origin or scheme-changing redirect")
	}
	return nil
}

// waitTurn atomically reserves a serialized future slot under rateMu so
// concurrent callers never stampede Open Library in the same millisecond.
func (c *HTTPClient) waitTurn(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.rateMu.Lock()
	gap := c.minGap
	if gap <= 0 {
		c.rateMu.Unlock()
		return nil
	}
	now := time.Now()
	slot := now
	if !c.nextSlot.IsZero() && c.nextSlot.After(now) {
		slot = c.nextSlot
	}
	c.nextSlot = slot.Add(gap)
	wait := slot.Sub(now)
	c.rateMu.Unlock()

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

func (c *HTTPClient) getJSON(ctx context.Context, endpoint string, out any) error {
	if c.initErr != nil {
		return c.initErr
	}
	if err := c.waitTurn(ctx); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.userAgent)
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
		return fmt.Errorf("openlibrary: unexpected HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxResponseBytes {
		return errors.New("openlibrary: response exceeds 1 MiB bound")
	}
	return json.Unmarshal(raw, out)
}

func normalizeWorkID(key string) string {
	k := strings.TrimSpace(key)
	k = strings.TrimPrefix(k, "/works/")
	k = strings.TrimPrefix(k, "works/")
	k = strings.TrimSpace(k)
	if !validWorkIDRe.MatchString(k) {
		return ""
	}
	return k
}

func normalizeAuthorID(key string) string {
	k := strings.TrimSpace(key)
	if !strings.HasPrefix(k, "/authors/") {
		return ""
	}
	id := strings.TrimPrefix(k, "/authors/")
	if !validAuthorIDRe.MatchString(id) {
		return ""
	}
	return id
}

// LookupByISBN resolves an ISBN-10 or ISBN-13 to its canonical Open Library Work.
func (c *HTTPClient) LookupByISBN(ctx context.Context, isbn string) (Work, error) {
	if c.initErr != nil {
		return Work{}, c.initErr
	}
	clean := cleanISBNDigits(isbn)
	if clean == "" {
		return Work{}, ErrNotFound
	}
	var ed struct {
		Title       string   `json:"title"`
		PublishDate string   `json:"publish_date"`
		ISBN13      []string `json:"isbn_13"`
		ISBN10      []string `json:"isbn_10"`
		Works       []struct {
			Key string `json:"key"`
		} `json:"works"`
		Authors []struct {
			Key string `json:"key"`
		} `json:"authors"`
		Languages []struct {
			Key string `json:"key"`
		} `json:"languages"`
	}
	if err := c.getJSON(ctx, c.baseURL+"/isbn/"+url.PathEscape(clean)+".json", &ed); err != nil {
		return Work{}, err
	}
	if len(ed.Works) == 0 {
		return Work{}, ErrNotFound
	}
	workID := normalizeWorkID(ed.Works[0].Key)
	if workID == "" {
		return Work{}, ErrNotFound
	}

	var wk struct {
		Title            string   `json:"title"`
		FirstPublishDate string   `json:"first_publish_date"`
		Subjects         []string `json:"subjects"`
		Authors          []struct {
			Author struct {
				Key string `json:"key"`
			} `json:"author"`
		} `json:"authors"`
	}
	if err := c.getJSON(ctx, c.baseURL+"/works/"+url.PathEscape(workID)+".json", &wk); err != nil {
		if errors.Is(err, ErrNotFound) {
			return Work{}, ErrNotFound
		}
		return Work{}, err
	}

	title := strings.TrimSpace(wk.Title)
	if title == "" {
		title = strings.TrimSpace(ed.Title)
	}
	if title == "" {
		return Work{}, ErrNotFound
	}

	// Resolve up to 2 primary author display names via strictly validated IDs.
	var authors []string
	authorIDs := make([]string, 0, 2)
	for _, a := range wk.Authors {
		if id := normalizeAuthorID(a.Author.Key); id != "" && len(authorIDs) < 2 {
			authorIDs = append(authorIDs, id)
		}
	}
	if len(authorIDs) == 0 {
		for _, a := range ed.Authors {
			if id := normalizeAuthorID(a.Key); id != "" && len(authorIDs) < 2 {
				authorIDs = append(authorIDs, id)
			}
		}
	}
	for _, aid := range authorIDs {
		var au struct {
			Name string `json:"name"`
		}
		if err := c.getJSON(ctx, c.baseURL+"/authors/"+url.PathEscape(aid)+".json", &au); err == nil && strings.TrimSpace(au.Name) != "" {
			authors = append(authors, strings.TrimSpace(au.Name))
		}
	}

	langs := make([]string, 0, len(ed.Languages))
	for _, l := range ed.Languages {
		code := strings.TrimPrefix(strings.TrimSpace(l.Key), "/languages/")
		if code != "" {
			langs = append(langs, code)
		}
	}

	return Work{
		ID:               workID,
		Title:            title,
		Authors:          authors,
		FirstPublishYear: extractYearFromDateString(wk.FirstPublishDate, ed.PublishDate),
		ISBN13:           sanitizeISBNList(ed.ISBN13, 13, 4),
		ISBN10:           sanitizeISBNList(ed.ISBN10, 10, 4),
		Languages:        langs,
		EditionCount:     1,
		Subjects:         wk.Subjects,
	}, nil
}

// Search queries Open Library's search index for canonical works matching title/author.
func (c *HTTPClient) Search(ctx context.Context, title, author string, year int) ([]Work, error) {
	if c.initErr != nil {
		return nil, c.initErr
	}
	t := strings.TrimSpace(title)
	if t == "" {
		return nil, nil
	}
	q := url.Values{}
	q.Set("title", t)
	if a := strings.TrimSpace(author); a != "" {
		q.Set("author", a)
	}
	q.Set("limit", "8")
	q.Set("fields", "key,title,author_name,first_publish_year,isbn,language,edition_count,subject")

	var resp struct {
		Docs []struct {
			Key              string   `json:"key"`
			Title            string   `json:"title"`
			AuthorName       []string `json:"author_name"`
			FirstPublishYear int      `json:"first_publish_year"`
			ISBN             []string `json:"isbn"`
			Language         []string `json:"language"`
			EditionCount     int      `json:"edition_count"`
			Subject          []string `json:"subject"`
		} `json:"docs"`
	}
	if err := c.getJSON(ctx, c.baseURL+"/search.json?"+q.Encode(), &resp); err != nil {
		return nil, err
	}

	out := make([]Work, 0, len(resp.Docs))
	for _, doc := range resp.Docs {
		id := normalizeWorkID(doc.Key)
		if id == "" || strings.TrimSpace(doc.Title) == "" {
			continue
		}
		out = append(out, Work{
			ID:               id,
			Title:            strings.TrimSpace(doc.Title),
			Authors:          doc.AuthorName,
			FirstPublishYear: doc.FirstPublishYear,
			ISBN13:           sanitizeISBNList(doc.ISBN, 13, 4),
			ISBN10:           sanitizeISBNList(doc.ISBN, 10, 4),
			Languages:        doc.Language,
			EditionCount:     doc.EditionCount,
			Subjects:         doc.Subject,
		})
	}
	return out, nil
}

func cleanISBNDigits(raw string) string {
	var sb strings.Builder
	sb.Grow(13)
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case r >= '0' && r <= '9':
			sb.WriteRune(r)
		case r == 'x' || r == 'X':
			sb.WriteByte('X')
		case r == '-' || r == ' ':
			continue
		default:
			return ""
		}
	}
	return sb.String()
}

func sanitizeISBNList(raw []string, wantLen int, maxCount int) []string {
	var out []string
	seen := make(map[string]struct{}, maxCount)
	for _, entry := range raw {
		if len(out) >= maxCount {
			break
		}
		clean := cleanISBNDigits(entry)
		if len(clean) != wantLen {
			continue
		}
		if wantLen == 13 && !isValidISBN13(clean) {
			continue
		}
		if wantLen == 10 && !isValidISBN10(clean) {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

func isValidISBN13(s string) bool {
	if len(s) != 13 || (!strings.HasPrefix(s, "978") && !strings.HasPrefix(s, "979")) {
		return false
	}
	sum := 0
	for i := 0; i < 13; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		d := int(s[i] - '0')
		if i%2 == 1 {
			sum += d * 3
		} else {
			sum += d
		}
	}
	return sum%10 == 0
}

func isValidISBN10(s string) bool {
	if len(s) != 10 {
		return false
	}
	sum := 0
	for i := 0; i < 10; i++ {
		var d int
		if i == 9 && s[i] == 'X' {
			d = 10
		} else if s[i] >= '0' && s[i] <= '9' {
			d = int(s[i] - '0')
		} else {
			return false
		}
		sum += d * (10 - i)
	}
	return sum%11 == 0
}

func extractYearFromDateString(candidates ...string) int {
	for _, s := range candidates {
		for i := 0; i+4 <= len(s); i++ {
			if s[i] >= '1' && s[i] <= '2' &&
				s[i+1] >= '0' && s[i+1] <= '9' &&
				s[i+2] >= '0' && s[i+2] <= '9' &&
				s[i+3] >= '0' && s[i+3] <= '9' {
				y, err := strconv.Atoi(s[i : i+4])
				if err == nil && y >= 1800 && y <= 2100 {
					return y
				}
			}
		}
	}
	return 0
}
