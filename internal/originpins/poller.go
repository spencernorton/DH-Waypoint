package originpins

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
)

const (
	maxFeedResponseBytes    = 1 << 20 // 1 MiB feed cap
	maxTorrentResponseBytes = 2 << 20 // 2 MiB .torrent cap
	maxPollRedirects        = 3
	maxObservationsPerPoll  = 128
	defaultPollTimeout      = 12 * time.Second
)

// ErrDomainOrTLSAnomaly flags lookalike domains, cross-host redirects, non-public
// resolved IPs (DNS rebinding / SSRF), non-443 ports, or scheme downgrades so
// callers can immediately trip the whole-origin kill switch.
var ErrDomainOrTLSAnomaly = errors.New("originpins: canonical domain or TLS anomaly")

// ErrPartialPollFailure indicates one or more pinned .torrent fetches failed
// transiently; callers MUST NOT advance origin_poll_runs.last_success_utc on
// partial failures.
var ErrPartialPollFailure = errors.New("originpins: partial canonical poll failure")

var (
	cgnatPrefix     = netip.PrefixFrom(netip.AddrFrom4([4]byte{100, 64, 0, 0}), 10)
	benchmarkPrefix = netip.PrefixFrom(netip.AddrFrom4([4]byte{198, 18, 0, 0}), 15)
	docV4Prefixes   = []netip.Prefix{
		netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 0, 2, 0}), 24),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{198, 51, 100, 0}), 24),
		netip.PrefixFrom(netip.AddrFrom4([4]byte{203, 0, 113, 0}), 24),
	}
	docV6Prefix = netip.PrefixFrom(netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8}), 32)
)

// IsPublicDialableIP returns true only for public global-unicast IP addresses,
// rejecting loopback, RFC1918 private, link-local / cloud metadata, CGNAT, ULA,
// unspecified, multicast, and IPv4-mapped non-public IPv6 addresses.
func IsPublicDialableIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() || addr.IsPrivate() ||
		addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() || addr.IsInterfaceLocalMulticast() {
		return false
	}
	if addr.Is4() {
		if cgnatPrefix.Contains(addr) || benchmarkPrefix.Contains(addr) {
			return false
		}
		for _, pfx := range docV4Prefixes {
			if pfx.Contains(addr) {
				return false
			}
		}
	} else if docV6Prefix.Contains(addr) {
		return false
	}
	return true
}

// FeedObservation is one canonical post parsed from an origin RSS/Atom feed.
type FeedObservation struct {
	CanonicalURL string
	Title        string
	ReleaseSlug  string
	InfoHashV1   []byte
	InfoHashV2   []byte
	TorrentURL   string
}

// CanonicalPoller polls domain-pinned canonical RSS/Atom feeds directly without
// trusting lookalike domains, cross-origin redirects, private IPs, or aggregators.
type CanonicalPoller struct {
	Client *http.Client
	// AllowHTTP permits plain http:// and loopback hosts ONLY in local hermetic
	// httptest suites. Production callers leave AllowHTTP=false so HTTPS on port
	// 443 + DNS-rebinding-safe public-IP dialing are strictly enforced.
	AllowHTTP bool
}

// ValidatePinnedURL ensures rawURL matches allowedHost (exact case-insensitive
// hostname match, no userinfo). When allowHTTP is false (production), it also
// requires https://, rejects raw IP literals, and pins port to default/443.
func ValidatePinnedURL(rawURL, allowedHost string, allowHTTP bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("%w: invalid canonical URL", ErrDomainOrTLSAnomaly)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(allowHTTP && scheme == "http") {
		return nil, fmt.Errorf("%w: disallowed scheme %q", ErrDomainOrTLSAnomaly, u.Scheme)
	}
	wantHost := strings.ToLower(strings.TrimSpace(allowedHost))
	gotHost := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if wantHost == "" || gotHost != wantHost {
		return nil, fmt.Errorf("%w: host %q does not match pinned host %q", ErrDomainOrTLSAnomaly, gotHost, wantHost)
	}
	if !allowHTTP {
		if _, parseErr := netip.ParseAddr(wantHost); parseErr == nil {
			return nil, fmt.Errorf("%w: raw IP literal host %q disallowed", ErrDomainOrTLSAnomaly, wantHost)
		}
		if port := u.Port(); port != "" && port != "443" {
			return nil, fmt.Errorf("%w: non-443 port %q disallowed", ErrDomainOrTLSAnomaly, port)
		}
	}
	return u, nil
}

func publicOnlyDialContext(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid dial target %q", ErrDomainOrTLSAnomaly, addr)
		}
		if port != "443" {
			return nil, fmt.Errorf("%w: disallowed dial port %q", ErrDomainOrTLSAnomaly, port)
		}
		if _, parseErr := netip.ParseAddr(host); parseErr == nil {
			return nil, fmt.Errorf("%w: raw IP dial target disallowed", ErrDomainOrTLSAnomaly)
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("%w: no DNS records for %q", ErrDomainOrTLSAnomaly, host)
		}
		// Reject the entire connection if ANY resolved IP is non-public (blocks DNS rebinding).
		for _, ip := range ips {
			if !IsPublicDialableIP(ip.IP) {
				return nil, fmt.Errorf("%w: host %q resolved to non-public IP", ErrDomainOrTLSAnomaly, host)
			}
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
	}
}

func (p *CanonicalPoller) pinnedHTTPClient(allowedHost string) *http.Client {
	allowHTTP := p != nil && p.AllowHTTP
	checkRedirect := func(req *http.Request, via []*http.Request) error {
		if len(via) > maxPollRedirects {
			return fmt.Errorf("%w: too many redirects", ErrDomainOrTLSAnomaly)
		}
		if req == nil || req.URL == nil {
			return fmt.Errorf("%w: nil redirect URL", ErrDomainOrTLSAnomaly)
		}
		if _, err := ValidatePinnedURL(req.URL.String(), allowedHost, allowHTTP); err != nil {
			return err
		}
		return nil
	}
	if p == nil || p.Client == nil {
		dialer := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
		tr := &http.Transport{
			Proxy:               nil, // never follow ambient proxy env for pinned canonical polls
			IdleConnTimeout:     30 * time.Second,
			TLSHandshakeTimeout: 8 * time.Second,
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		}
		if !allowHTTP {
			tr.DialContext = publicOnlyDialContext(dialer)
		} else {
			tr.DialContext = dialer.DialContext
		}
		return &http.Client{
			Timeout:       defaultPollTimeout,
			Transport:     tr,
			CheckRedirect: checkRedirect,
		}
	}
	cloned := *p.Client
	if cloned.Timeout <= 0 {
		cloned.Timeout = defaultPollTimeout
	}
	if !allowHTTP {
		dialer := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
		var tr *http.Transport
		if baseTr, ok := cloned.Transport.(*http.Transport); ok && baseTr != nil {
			tr = baseTr.Clone()
		} else {
			tr = &http.Transport{TLSHandshakeTimeout: 8 * time.Second}
		}
		tr.Proxy = nil
		if tr.IdleConnTimeout <= 0 {
			tr.IdleConnTimeout = 30 * time.Second
		}
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			tlsCfg := tr.TLSClientConfig.Clone()
			if tlsCfg.MinVersion < tls.VersionTLS12 {
				tlsCfg.MinVersion = tls.VersionTLS12
			}
			tr.TLSClientConfig = tlsCfg
		}
		tr.DialContext = publicOnlyDialContext(dialer)
		cloned.Transport = tr
	}
	cloned.CheckRedirect = checkRedirect
	return &cloned
}

// PollOrigin fetches and parses the canonical RSS/Atom feed for cfg.
// Bounds total fetched observations per poll (`maxObservationsPerPoll`), rejects
// private torrents, and returns ErrPartialPollFailure if any pinned `.torrent`
// download or parse fails so callers NEVER advance `last_success_utc` on a
// degraded/partial poll!
func (p *CanonicalPoller) PollOrigin(ctx context.Context, cfg OriginConfig, polledAt time.Time) ([]OriginPin, error) {
	if !cfg.Enabled {
		return nil, errors.New("originpins: origin config disabled")
	}
	if strings.TrimSpace(cfg.OriginID) == "" || strings.TrimSpace(cfg.AllowedHost) == "" || strings.TrimSpace(cfg.FeedURL) == "" {
		return nil, fmt.Errorf("%w: incomplete origin configuration", ErrDomainOrTLSAnomaly)
	}
	allowHTTP := p != nil && p.AllowHTTP
	feedURL, err := ValidatePinnedURL(cfg.FeedURL, cfg.AllowedHost, allowHTTP)
	if err != nil {
		return nil, err
	}
	if polledAt.IsZero() {
		polledAt = time.Now().UTC()
	}
	polledAt = polledAt.UTC().Truncate(time.Second)

	client := p.pinnedHTTPClient(cfg.AllowedHost)
	defer client.CloseIdleConnections()

	body, err := p.fetchBounded(ctx, client, feedURL.String(), cfg.AllowedHost, maxFeedResponseBytes)
	if err != nil {
		return nil, err
	}
	observations, err := ParseFeedObservations(body, cfg.AllowedHost, allowHTTP)
	if err != nil {
		return nil, err
	}
	if len(observations) > maxObservationsPerPoll {
		observations = observations[:maxObservationsPerPoll]
	}

	pins := make([]OriginPin, 0, len(observations))
	var failedCount int
	for _, obs := range observations {
		if obs.TorrentURL == "" {
			continue
		}
		torrentBytes, err := p.fetchBounded(ctx, client, obs.TorrentURL, cfg.AllowedHost, maxTorrentResponseBytes)
		if err != nil {
			if errors.Is(err, ErrDomainOrTLSAnomaly) {
				return nil, err
			}
			failedCount++
			continue
		}
		validated, err := metainfo.ParseTorrentBytes(torrentBytes, nil)
		if err != nil {
			failedCount++
			continue
		}
		// Never admit or pin private-tracker torrents.
		if validated.Info.Private != nil && *validated.Info.Private {
			continue
		}
		pin, err := NewPinFromValidated(cfg.OriginID, obs.CanonicalURL, obs.Title, validated, polledAt)
		if err != nil {
			failedCount++
			continue
		}
		// If the feed post also advertised explicit magnet hashes, verify they agree
		// with the downloaded .torrent file before trusting the observation!
		if len(obs.InfoHashV1) == 20 && (len(pin.InfoHashV1) != 20 || !equalBytes(obs.InfoHashV1, pin.InfoHashV1)) {
			return nil, fmt.Errorf("%w: feed magnet v1 hash disagrees with official .torrent", ErrDomainOrTLSAnomaly)
		}
		if len(obs.InfoHashV2) == 32 && (len(pin.InfoHashV2) != 32 || !equalBytes(obs.InfoHashV2, pin.InfoHashV2)) {
			return nil, fmt.Errorf("%w: feed magnet v2 hash disagrees with official .torrent", ErrDomainOrTLSAnomaly)
		}
		pins = append(pins, pin)
	}
	if failedCount > 0 {
		return pins, fmt.Errorf("%w: %d pinned torrent fetch(es) failed", ErrPartialPollFailure, failedCount)
	}
	if len(pins) == 0 {
		return nil, fmt.Errorf("%w: zero verifiable torrent pins in feed", ErrPartialPollFailure)
	}
	return pins, nil
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (p *CanonicalPoller) fetchBounded(ctx context.Context, client *http.Client, rawURL, allowedHost string, limit int64) ([]byte, error) {
	allowHTTP := p != nil && p.AllowHTTP
	if _, err := ValidatePinnedURL(rawURL, allowedHost, allowHTTP); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "DH-Waypoint-OriginPins/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("originpins: HTTP %d from %s", resp.StatusCode, allowedHost)
	}
	if resp.Request != nil && resp.Request.URL != nil {
		if _, err := ValidatePinnedURL(resp.Request.URL.String(), allowedHost, allowHTTP); err != nil {
			return nil, err
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("originpins: response exceeded %d-byte safety limit", limit)
	}
	return data, nil
}

type rssDocument struct {
	XMLName xml.Name `xml:"rss"`
	Channel struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
	Content     string `xml:"encoded"`
	Enclosure   struct {
		URL  string `xml:"url,attr"`
		Type string `xml:"type,attr"`
	} `xml:"enclosure"`
}

type atomDocument struct {
	XMLName xml.Name    `xml:"feed"`
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	Title   string     `xml:"title"`
	Links   []atomLink `xml:"link"`
	Summary string     `xml:"summary"`
	Content string     `xml:"content"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

var (
	magnetV1Re   = regexp.MustCompile(`(?i)xt=urn:btih:([0-9a-f]{40})\b`)
	magnetV2Re   = regexp.MustCompile(`(?i)xt=urn:btmh:1220([0-9a-f]{64})\b`)
	torrentURLRe = regexp.MustCompile(`https?://[^\s"'<>]+\.torrent(?:\?[^\s"'<>]*)?`)
)

// ParseFeedObservations parses an RSS 2.0 or Atom feed and extracts only posts
// whose canonical link (and optional .torrent URL) strictly match allowedHost.
func ParseFeedObservations(raw []byte, allowedHost string, allowHTTP bool) ([]FeedObservation, error) {
	var out []FeedObservation
	var rss rssDocument
	if err := xml.Unmarshal(raw, &rss); err == nil && len(rss.Channel.Items) > 0 {
		for _, item := range rss.Channel.Items {
			obs, ok := buildObservation(item.Title, item.Link, item.Enclosure.URL, item.Description+" "+item.Content, allowedHost, allowHTTP)
			if ok {
				out = append(out, obs)
			}
		}
		return out, nil
	}
	var atom atomDocument
	if err := xml.Unmarshal(raw, &atom); err == nil && len(atom.Entries) > 0 {
		for _, entry := range atom.Entries {
			var canonicalLink, torrentLink string
			for _, l := range entry.Links {
				href := strings.TrimSpace(l.Href)
				if href == "" {
					continue
				}
				if strings.EqualFold(l.Type, "application/x-bittorrent") || strings.HasSuffix(strings.ToLower(href), ".torrent") {
					if torrentLink == "" {
						torrentLink = href
					}
				} else if l.Rel == "" || l.Rel == "alternate" {
					if canonicalLink == "" {
						canonicalLink = href
					}
				}
			}
			obs, ok := buildObservation(entry.Title, canonicalLink, torrentLink, entry.Summary+" "+entry.Content, allowedHost, allowHTTP)
			if ok {
				out = append(out, obs)
			}
		}
		return out, nil
	}
	return nil, errors.New("originpins: feed is neither valid RSS 2.0 nor Atom")
}

func buildObservation(title, link, enclosureURL, body, allowedHost string, allowHTTP bool) (FeedObservation, bool) {
	title = strings.TrimSpace(title)
	slug := NormalizeReleaseSlug(title)
	if title == "" || slug == "" {
		return FeedObservation{}, false
	}
	canonicalURL, err := ValidatePinnedURL(link, allowedHost, allowHTTP)
	if err != nil {
		return FeedObservation{}, false
	}
	obs := FeedObservation{
		CanonicalURL: canonicalURL.String(),
		Title:        title,
		ReleaseSlug:  slug,
	}
	if m := magnetV1Re.FindStringSubmatch(body); len(m) == 2 {
		if b, err := hex.DecodeString(strings.ToLower(m[1])); err == nil && len(b) == 20 {
			obs.InfoHashV1 = b
		}
	}
	if m := magnetV2Re.FindStringSubmatch(body); len(m) == 2 {
		if b, err := hex.DecodeString(strings.ToLower(m[1])); err == nil && len(b) == 32 {
			obs.InfoHashV2 = b
		}
	}
	candidates := []string{enclosureURL}
	candidates = append(candidates, torrentURLRe.FindAllString(body, 4)...)
	for _, cand := range candidates {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		if tu, err := ValidatePinnedURL(cand, allowedHost, allowHTTP); err == nil {
			obs.TorrentURL = tu.String()
			break
		}
	}
	return obs, true
}
