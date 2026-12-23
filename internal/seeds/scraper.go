package seeds

import (
	"context"
	"errors"
	"net"
	"net/url"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/anacrolix/torrent/tracker"
	"github.com/anacrolix/torrent/types/infohash"
	"go.uber.org/zap"
)

// ErrAllTrackersUnreachable is returned when packets were due but no tracker in
// the pool answered. Callers must not mistake that for unknown swarms.
var ErrAllTrackersUnreachable = errors.New("seeds: all trackers unreachable")

// ScrapeOutcome is the aggregated result for one info-hash across the whole
// tracker pool. Seeders/Leechers/Completed are the max seen at any single
// tracker (a hash present on any tracker is found); BestTracker is the tracker
// that reported the max seeders.
type ScrapeOutcome struct {
	TrackerKnown      bool
	Seeders           int32
	Leechers          int32
	Completed         int32
	BestTracker       string
	RespondedTrackers int
}

// Positive reports a live swarm — the authoritative signal we surface. A hash
// that is TrackerKnown but not Positive has reported zero active peers
// (known-zero). This observation alone does not establish swarm death.
// A hash that is not TrackerKnown has unresolved tracker coverage.
func (o ScrapeOutcome) Positive() bool { return o.Seeders > 0 || o.Leechers > 0 }

// Class buckets the outcome for metrics/reporting: "positive" (live swarm),
// "known_zero" (a tracker knows the hash but reports zero active peers), or
// "unknown" (no tracker in the pool established knowledge of it).
func (o ScrapeOutcome) Class() string {
	switch {
	case o.Positive():
		return "positive"
	case o.TrackerKnown:
		return "known_zero"
	default:
		return "unknown"
	}
}

// mergeResult folds one tracker's scrape numbers for a single hash into the
// running cross-pool outcome. Seeders/Leechers/Completed are taken as the max
// across trackers; BestTracker follows the max seeders. A tracker reporting all
// zeros does not know the hash and is ignored.
func mergeResult(o *ScrapeOutcome, trackerURL string, seeders, leechers, completed int32) {
	if seeders <= 0 && leechers <= 0 && completed <= 0 {
		return
	}
	o.TrackerKnown = true
	if seeders > o.Seeders {
		o.Seeders = seeders
		o.BestTracker = trackerURL
	}
	if leechers > o.Leechers {
		o.Leechers = leechers
	}
	if completed > o.Completed {
		o.Completed = completed
	}
}

// Scraper performs BEP-15 UDP tracker scrapes across the configured pool. The
// anacrolix/torrent tracker client owns the wire protocol (connect handshake,
// scrape packet); this type adds pool fan-out, one retransmit, pacing and
// per-hash max aggregation.
type Scraper struct {
	cfg     Config
	metrics *Metrics
	logger  *zap.SugaredLogger
	health  *trackerHealthRegistry
	// Test seams standing in for the network.
	scrape    func(context.Context, string, []infohash.T) ([]scrapeItem, error)
	preflight func(context.Context, string) error
	resolver  *net.Resolver // nil is the system's
}

// NewScraper builds a Scraper. metrics may be nil (the CLI path constructs its
// own); per-tracker counters are guarded accordingly.
func NewScraper(cfg Config, metrics *Metrics, logger *zap.SugaredLogger) *Scraper {
	return &Scraper{
		cfg:     cfg,
		metrics: metrics,
		logger:  logger,
		health:  newTrackerHealthRegistry(),
	}
}

func (s *Scraper) cooldownActive() bool {
	return s.scrape == nil && s.preflight == nil
}

const (
	// chunkScrapeRetries retransmits a packet that got no answer before giving
	// up on that chunk. UDP is lossy and public trackers drop packets under
	// sustained load, so a single failure is almost always transient.
	chunkScrapeRetries = 1
	// maxConsecutiveChunkFails drops a tracker for the rest of the batch after
	// this many chunks in a row without an answer.
	maxConsecutiveChunkFails = 4
)

// scrapeItem is the per-infohash numbers taken from a tracker scrape response,
// decoupled from the anacrolix result type so scraping is unit-testable
// without a live network client.
type scrapeItem struct {
	Seeders, Leechers, Completed int32
}

// chunkScrapeFunc scrapes one chunk of infohashes against a single tracker,
// returning per-hash numbers index-aligned with the chunk (a tracker may
// return a shorter prefix).
type chunkScrapeFunc func(ctx context.Context, chunk []infohash.T) ([]scrapeItem, error)

// trackerPool is the set of trackers that passed preflight, reused for one batch.
type trackerPool struct {
	s      *Scraper
	conns  []*trackerConn
	failed []string // did not even connect
}

// trackerConn is one tracker's state for the length of a batch.
type trackerConn struct {
	url    string
	scrape chunkScrapeFunc
	close  func()

	mu        sync.Mutex
	next      time.Time // earliest moment for this tracker's next packet
	fails     int       // chunks in a row without an answer
	attempted bool
	answered  bool
}

// open resolves and connects the tracker pool once per batch, before any
// admission lock is taken, so an offline VPN or a broken resolver aborts
// without holding rows.
func (s *Scraper) open(ctx context.Context) (*trackerPool, error) {
	urls := s.health.SelectActive(s.cfg.TrackerUrls, min(2, len(s.cfg.TrackerUrls)), s.cooldownActive())
	conns := make([]*trackerConn, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Go(func() {
			c, err := s.connect(ctx, u)
			if err != nil {
				s.trackerResult(u, "error")
				s.logger.Debugw("seeds: tracker preflight failed", "tracker", u, "err", err)
				return
			}
			conns[i] = c
		})
	}
	wg.Wait()
	p := &trackerPool{s: s}
	for i, c := range conns {
		if c != nil {
			p.conns = append(p.conns, c)
		} else {
			p.failed = append(p.failed, urls[i])
		}
	}
	if err := ctx.Err(); err != nil {
		p.close()
		return nil, err
	}
	if len(p.conns) == 0 {
		return nil, ErrAllTrackersUnreachable
	}
	return p, nil
}

func (s *Scraper) connect(ctx context.Context, trackerURL string) (*trackerConn, error) {
	if s.preflight != nil {
		if err := s.preflight(ctx, trackerURL); err != nil {
			return nil, err
		}
	}
	if s.scrape != nil {
		return &trackerConn{url: trackerURL, close: func() {}, scrape: func(ctx context.Context, chunk []infohash.T) ([]scrapeItem, error) {
			return s.scrape(ctx, trackerURL, chunk)
		}}, nil
	}
	scrape, closeClient, err := s.initNetworkTracker(ctx, trackerURL)
	if err != nil {
		return nil, err
	}
	return &trackerConn{url: trackerURL, scrape: scrape, close: closeClient}, nil
}

// close releases the clients and records a failure for every tracker that was
// dropped or never answered. A small batch ends before a dead tracker reaches the
// drop limit. When most stayed silent, the fault is most likely on this side.
func (p *trackerPool) close() {
	failed := p.failed
	for _, c := range p.conns {
		if !c.live() || c.silent() {
			failed = append(failed, c.url)
		}
		c.close()
	}
	if n, _ := p.responded(); 2*n >= len(p.conns)+len(p.failed) {
		for _, u := range failed {
			p.s.health.RecordFailure(u, p.s.cooldownActive())
		}
	}
}

func (c *trackerConn) silent() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fails > 0 && !c.answered
}

func (c *trackerConn) live() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fails < maxConsecutiveChunkFails
}

// live reports whether any tracker is still worth asking in this batch.
func (p *trackerPool) live() bool {
	return slices.ContainsFunc(p.conns, (*trackerConn).live)
}

// responded counts the distinct trackers that answered during this batch, and
// down reports that packets went out but nobody is answering (any more).
func (p *trackerPool) responded() (n int, down bool) {
	attempted, healthy := false, false
	for _, c := range p.conns {
		c.mu.Lock()
		attempted = attempted || c.attempted
		if c.answered {
			n++
			healthy = healthy || c.fails < maxConsecutiveChunkFails
		}
		c.mu.Unlock()
	}
	return n, attempted && !healthy
}

// scrapeChunk asks every live tracker about one packet of hashes at the same
// time and merges the answers. The second result lists the trackers that
// answered; none means there is no observation at all.
func (p *trackerPool) scrapeChunk(ctx context.Context, hashes [][]byte) (map[string]*ScrapeOutcome, []string) {
	out := make(map[string]*ScrapeOutcome, len(hashes))
	ihs := make([]infohash.T, len(hashes))
	for i, h := range hashes {
		copy(ihs[i][:], h)
		out[string(h)] = &ScrapeOutcome{}
	}
	answers := make([][]scrapeItem, len(p.conns))
	var wg sync.WaitGroup
	for i, c := range p.conns {
		if c.live() {
			wg.Go(func() { answers[i] = p.ask(ctx, c, ihs) })
		}
	}
	wg.Wait()
	var answered []string
	for i, items := range answers {
		if items == nil {
			continue
		}
		answered = append(answered, p.conns[i].url)
		for j := range min(len(items), len(hashes)) {
			o := out[string(hashes[j])]
			o.RespondedTrackers++
			mergeResult(o, p.conns[i].url, items[j].Seeders, items[j].Leechers, items[j].Completed)
		}
	}
	return out, answered
}

// ask sends one packet to one tracker and returns its answer, or nil when the
// tracker stayed silent.
func (p *trackerPool) ask(ctx context.Context, c *trackerConn, ihs []infohash.T) []scrapeItem {
	for attempt := 0; ; attempt++ {
		if c.pace(ctx, p.s.cfg.PerTrackerInterval) != nil {
			return nil
		}
		start := time.Now()
		cctx, cancel := ctx, context.CancelFunc(func() {})
		if p.s.cfg.ScrapeTimeout > 0 {
			cctx, cancel = context.WithTimeout(ctx, p.s.cfg.ScrapeTimeout)
		}
		items, err := c.scrape(cctx, ihs)
		cancel()
		if err == nil {
			c.mu.Lock()
			c.answered, c.fails = true, 0
			c.mu.Unlock()
			p.s.health.RecordSuccess(c.url, time.Since(start))
			p.s.trackerResult(c.url, "ok")
			return append([]scrapeItem{}, items...)
		}
		if ctx.Err() != nil {
			return nil // cancelled by the caller: says nothing about the tracker
		}
		unreachable := isImmediateUnreachableErr(err)
		if attempt < chunkScrapeRetries && !unreachable {
			continue
		}
		c.mu.Lock()
		c.fails++
		if unreachable {
			c.fails = maxConsecutiveChunkFails
		}
		c.mu.Unlock()
		p.s.trackerResult(c.url, "error")
		p.s.logger.Debugw("seeds: tracker scrape chunk failed", "tracker", c.url, "err", err)
		return nil
	}
}

// pace reserves the tracker's next packet slot and waits for it. Chunks already
// start one interval apart, so this only waits after a retransmit used a slot.
func (c *trackerConn) pace(ctx context.Context, interval time.Duration) error {
	c.mu.Lock()
	c.attempted = true
	at := time.Now()
	if c.next.After(at) {
		at = c.next
	}
	c.next = at.Add(interval)
	c.mu.Unlock()
	return sleepUntil(ctx, at)
}

func sleepUntil(ctx context.Context, at time.Time) error {
	wait := time.Until(at)
	if wait <= 0 {
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return nil
	}
}

// initNetworkTracker resolves the tracker's host and initializes the UDP
// tracker client before any database admission locks are acquired.
func (s *Scraper) initNetworkTracker(ctx context.Context, trackerURL string) (chunkScrapeFunc, func(), error) {
	u, err := url.Parse(trackerURL)
	if err != nil {
		return nil, nil, err
	}
	host := u.Hostname()
	if host == "" {
		return nil, nil, errors.New("seeds: empty tracker host")
	}
	if net.ParseIP(host) == nil {
		ip, err := s.resolve(ctx, host)
		if err != nil {
			return nil, nil, err
		}
		if u.Scheme == "udp" { // every other scheme needs its name or address family
			u.Host = net.JoinHostPort(ip.String(), u.Port())
		}
	}
	cl, err := tracker.NewClient(u.String(), tracker.NewClientOpts{})
	if err != nil {
		return nil, nil, err
	}
	connected := func(ctx context.Context, chunk []infohash.T) ([]scrapeItem, error) {
		resp, err := cl.Scrape(ctx, chunk)
		if err != nil {
			return nil, err
		}
		items := make([]scrapeItem, len(resp))
		for i := range resp {
			items[i] = scrapeItem{Seeders: resp[i].Seeders, Leechers: resp[i].Leechers, Completed: resp[i].Completed}
		}
		return items, nil
	}
	return connected, func() { _ = cl.Close() }, nil
}

// resolve looks a tracker up once per batch: given a name, the client would ask
// again for every packet, while the torrents in it are locked. A lost query is
// repeated here because Go's resolver waits five seconds before it does.
func (s *Scraper) resolve(ctx context.Context, host string) (net.IP, error) {
	var addrs []net.IPAddr
	var err error
	for range 3 {
		tryCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		addrs, err = s.resolver.LookupIPAddr(tryCtx, host)
		cancel()
		if err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	v4 := slices.IndexFunc(addrs, func(a net.IPAddr) bool { return a.IP.To4() != nil })
	return addrs[max(0, v4)].IP, nil
}

func isImmediateUnreachableErr(err error) bool {
	if err == nil {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	return errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ECONNREFUSED)
}

func (s *Scraper) trackerResult(trackerURL, result string) {
	if s.metrics != nil {
		s.metrics.trackerScrapes.WithLabelValues(trackerURL, result).Inc()
	}
}
