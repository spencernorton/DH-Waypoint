package csamblocklist

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bits-and-blooms/bloom/v3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"go.uber.org/zap"
)

// ErrLocalObservationsLoad indicates that csam_local_observations could not be
// synchronized from PostgreSQL during a refresh.
var ErrLocalObservationsLoad = errors.New("csamblocklist: load local observations")

// service is the live Manager implementation. Exposed via the Manager
// interface; constructed by the factory in csamblocklistfx.
//
// Concurrency model:
//   - active is an atomic pointer to the current bloom filter; reads
//     (IsBlocked / Filter) are lock-free.
//   - Refresh builds a fresh bloom filter from every configured feed
//     in parallel, then atomically swaps active. No reader sees a
//     partially-built filter.
//   - perFeed status map is protected by mutex; touched only by
//     Refresh and by Snapshot diagnostics.
//   - pending holds the matches Observe saw since the last refresh. The
//     bloom filter is read without a lock and cannot take a new entry, so
//     they wait in this small locked set until Refresh has loaded them
//     from csam_local_observations. pendingN lets lookups skip the lock
//     while the set is empty.
type service struct {
	cfg     Config
	metrics *Metrics
	logger  *zap.SugaredLogger
	client  *http.Client

	active atomic.Pointer[bloom.BloomFilter]

	mu      sync.Mutex
	perFeed map[string]FeedStatus
	// lastGoodEntries caches the most recent SUCCESSFUL fetch result
	// per feed URL. On Refresh, feeds that succeed update their cache
	// entry; feeds that fail retain their previous cache. The union
	// bloom is rebuilt from the cache for ALL feeds, so a transient
	// feed outage does not drop previously loaded entries (Jeeves
	// review finding: "Feed refresh failures drop previously loaded
	// blocklist entries"). A feed that has NEVER succeeded simply
	// has no cache entry and contributes nothing.
	lastGoodEntries map[string][][DoubleHashLen]byte
	// lastGoodLocal is the same cache for this instance's own
	// observations, used when the table cannot be read while external
	// feeds are active. In local-only mode (no feeds), the active bloom
	// filter itself preserves all loaded local observations so this
	// ~32B/entry slice is released after building the bloom.
	lastGoodLocal    [][DoubleHashLen]byte
	hasLocalInActive bool
	lastLocalCount   int
	lastRefreshAt    time.Time
	entryCount       atomic.Int64
	// refreshMu keeps two refreshes from interleaving: the later swap
	// must not install a filter older than the pending entries the
	// earlier one already released.
	refreshMu sync.Mutex

	// pool reads and writes csam_local_observations. Nil keeps
	// observations in memory only.
	pool     lazy.Lazy[*pgxpool.Pool]
	exporter interface {
		export(context.Context, protocol.InfoHash, string, bool)
	}

	// observeMu keeps Refresh from saving a pending hash while the Observe
	// that admitted it is still saving it: that INSERT tells which rows are
	// new, and only those are exported.
	observeMu sync.RWMutex
	pendingMu sync.RWMutex
	pending   map[[DoubleHashLen]byte]string // double hash -> source
	pendingN  atomic.Int64
}

// newSafeHTTPTransport builds a cloned http.Transport whose DialContext blocks
// private/loopback/link-local SSRF targets (unless the exact host was
// explicitly configured as a loopback test target) and tries IPv4 public
// addresses ahead of IPv6 so dual-stack HTTPS hosts work reliably on IPv4-only
// or IPv6-DROP VPN environments.
func newSafeHTTPTransport(allowedLoopbackHosts map[string]bool) *http.Transport {
	baseDialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		lowerHost := strings.ToLower(host)
		if allowedLoopbackHosts[lowerHost] && isLoopbackHost(lowerHost) {
			return baseDialer.DialContext(ctx, network, addr)
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		var v4s, v6s []string
		for _, ip := range ips {
			clean := ip.Unmap()
			if !protocol.IsPublicAddr(clean) {
				return nil, fmt.Errorf("csamblocklist: refusing non-public address for host %q", host)
			}
			if clean.Is4() {
				v4s = append(v4s, clean.String())
			} else {
				v6s = append(v6s, clean.String())
			}
		}
		candidates := append(v4s, v6s...)
		if len(candidates) == 0 {
			return nil, fmt.Errorf("csamblocklist: no public addresses resolved for host %q", host)
		}
		var dialErrs []error
		for _, ipStr := range candidates {
			if ctx.Err() != nil {
				dialErrs = append(dialErrs, ctx.Err())
				break
			}
			conn, dialErr := baseDialer.DialContext(ctx, network, net.JoinHostPort(ipStr, port))
			if dialErr == nil {
				return conn, nil
			}
			dialErrs = append(dialErrs, dialErr)
		}
		return nil, errors.Join(dialErrs...)
	}
	return transport
}

// NewService constructs the live Manager. The bloom filter starts
// empty (every IsBlocked returns false until the first Refresh
// completes); the worker triggers Refresh asynchronously on startup.
func NewService(cfg Config, logger *zap.SugaredLogger, metrics *Metrics) Manager {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	cfg = sanitizeConfig(cfg)
	allowedLoopback := make(map[string]bool)
	for _, u := range cfg.FeedUrls {
		if parsed, err := url.Parse(u); err == nil {
			h := strings.ToLower(parsed.Hostname())
			if isLoopbackHost(h) {
				allowedLoopback[h] = true
			}
		}
	}
	transport := newSafeHTTPTransport(allowedLoopback)
	s := &service{
		cfg:     cfg,
		metrics: metrics,
		logger:  logger,
		client: &http.Client{
			Timeout:   cfg.FeedFetchTimeout,
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 3 {
					return errors.New("csamblocklist: too many feed redirects")
				}
				if !isSafeUpstreamURL(req.URL.String()) {
					return errors.New("csamblocklist: refusing insecure feed redirect")
				}
				if len(via) > 0 && via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
					return errors.New("csamblocklist: refusing https-to-http feed redirect downgrade")
				}
				return nil
			},
		},
		perFeed:         make(map[string]FeedStatus, len(cfg.FeedUrls)),
		lastGoodEntries: make(map[string][][DoubleHashLen]byte, len(cfg.FeedUrls)),
		pending:         make(map[[DoubleHashLen]byte]string),
	}
	// Empty bloom so reads before first refresh are O(1) and return
	// false for every hash. Sized to operator's configured capacity
	// so post-Refresh swaps don't change allocation behaviour.
	empty := bloom.NewWithEstimates(maxUint(cfg.BloomCapacity, 1), cfg.BloomFalsePositiveRate)
	s.active.Store(empty)
	for _, u := range cfg.FeedUrls {
		if u == "" {
			continue
		}
		s.perFeed[u] = FeedStatus{URL: u}
	}
	return s
}

// New is the factory used by csamblocklistfx. It always returns the live
// service: the filter also holds this instance's own banned-keyword
// matches, which must be remembered with no feed configured and with
// feeds switched off. Config.Enabled switches the outside feeds only.
func New(cfg Config, logger *zap.SugaredLogger, metrics *Metrics, pool lazy.Lazy[*pgxpool.Pool], exp Exporter) Manager {
	s := NewService(cfg, logger, metrics).(*service)
	s.pool = pool
	s.exporter, _ = exp.(interface {
		export(context.Context, protocol.InfoHash, string, bool)
	})
	return s
}

// IsBlocked is the hot-path call. Atomic load + bloom test; the lock is
// taken only while an observation waits for the next refresh.
func (s *service) IsBlocked(infoHash protocol.InfoHash) bool {
	if s.metrics != nil {
		s.metrics.LookupsTotal.Inc()
	}
	return s.blocked(DoubleHash(infoHash))
}

func (s *service) isBlockedPrefetch(infoHash protocol.InfoHash) bool {
	if !s.IsBlocked(infoHash) {
		return false
	}
	if s.metrics != nil {
		s.metrics.PrefetchBlocksTotal.Inc()
	}
	return true
}

// IsBlockedPrefetch checks whether infoHash is blocked on a pre-fetch crawler
// path (discovery, get_peers, scrape, or BEP-9 egress) and increments
// PrefetchBlocksTotal when blocked. Callers after metadata fetch should use
// Manager.IsBlocked so post-fetch checks do not inflate pre-fetch metrics.
func IsBlockedPrefetch(mgr Manager, infoHash protocol.InfoHash) bool {
	if mgr == nil {
		return false
	}
	if pm, ok := mgr.(interface{ isBlockedPrefetch(protocol.InfoHash) bool }); ok {
		return pm.isBlockedPrefetch(infoHash)
	}
	return mgr.IsBlocked(infoHash)
}

func (s *service) blocked(dh [DoubleHashLen]byte) bool {
	// Pending first: Refresh installs the new filter before it empties the
	// pending set, so a remembered hash is always in the one read second.
	if s.pendingN.Load() != 0 {
		s.pendingMu.RLock()
		_, ok := s.pending[dh]
		s.pendingMu.RUnlock()
		if ok {
			return true
		}
	}
	bf := s.active.Load()
	return bf != nil && bf.Test(dh[:])
}

// Filter returns the unblocked subset, mirroring BlockingManager.Filter
// signature so call sites read consistently.
func (s *service) Filter(infoHashes []protocol.InfoHash) []protocol.InfoHash {
	out := infoHashes[:0:len(infoHashes)]
	for _, h := range infoHashes {
		if s.metrics != nil {
			s.metrics.LookupsTotal.Inc()
		}
		if s.blocked(DoubleHash(h)) {
			if s.metrics != nil {
				s.metrics.PrefetchBlocksTotal.Inc()
			}
			continue
		}
		out = append(out, h)
	}
	return out
}

// Observe remembers the identities of one torrent whose name or file
// paths matched the built-in banned-keyword list. Lookups reject them
// from this call on. The double hashes go to csam_local_observations so
// a restart keeps them, and to the export log. A hash the table already
// holds is not exported a second time.
func (s *service) Observe(ctx context.Context, source string, infoHashes ...protocol.InfoHash) {
	if s.metrics != nil {
		s.metrics.KeywordMatchesTotal.WithLabelValues(source).Inc()
	}
	s.remember(ctx, source, infoHashes)
}

// remember blocks the hashes from now on, saves them and exports the new ones.
func (s *service) remember(ctx context.Context, source string, infoHashes []protocol.InfoHash) {
	fresh := s.admit(ctx, source, infoHashes)
	if s.exporter == nil {
		return
	}
	reason, allowUpstream := exportPolicyForSource(source)
	for _, h := range fresh {
		s.exporter.export(ctx, h, reason, allowUpstream)
	}
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func exportPolicyForSource(source string) (reason string, allowUpstream bool) {
	switch source {
	case "admission_processor", "processor_exclusion":
		// External processor CSAM exclusions are persisted locally only —
		// never POSTed to community upstream feeds — so a plugin false
		// positive cannot poison shared feeds or block admission on HTTP I/O.
		return "processor_csam", false
	case "admission_stage0":
		return "banned_keyword", false
	case "crawler_wire_alias":
		// Wire-ID aliases learned locally from a v2 feed match are local-only.
		return "wire_alias", false
	default:
		return "banned_keyword", true
	}
}

// admit puts the hashes in the pending set and in the table, and returns
// those that were newly persisted (or newly added when running without a DB).
func (s *service) admit(ctx context.Context, source string, infoHashes []protocol.InfoHash) []protocol.InfoHash {
	s.observeMu.RLock()
	defer s.observeMu.RUnlock()
	// The pending set is exact. The filter is not: it can answer yes for a
	// hash it never held, and a feed can drop an entry later, so neither
	// may keep a match out of the table.
	fresh := make([]protocol.InfoHash, 0, len(infoHashes))
	s.pendingMu.Lock()
	for _, h := range infoHashes {
		dh := DoubleHash(h)
		if _, ok := s.pending[dh]; !ok {
			s.pending[dh] = source
			fresh = append(fresh, h)
		}
	}
	pendingLen := int64(len(s.pending))
	s.pendingN.Store(pendingLen)
	s.pendingMu.Unlock()
	if len(fresh) == 0 {
		return nil
	}
	if s.metrics != nil {
		// Reflect newly enforced pending entries immediately so operator
		// dashboards do not lag behind live enforcement until the 6h refresh.
		s.mu.Lock()
		localTotal := int64(s.lastLocalCount) + pendingLen
		feedTotal := int64(0)
		for _, entries := range s.lastGoodEntries {
			feedTotal += int64(len(entries))
		}
		s.mu.Unlock()
		s.metrics.FeedEntriesGauge.WithLabelValues("local").Set(float64(localTotal))
		s.metrics.EntriesGauge.Set(float64(feedTotal + localTotal))
	}
	if s.pool == nil {
		return fresh
	}
	pool, err := s.pool.Get()
	if err == nil {
		fresh, err = saveObservations(ctx, pool, source, fresh)
	}
	if err != nil {
		// Keep entries in the pending set so Refresh / shutdown Flush persists
		// them, and skip exporting unverified duplicates on transient DB errors.
		s.logger.Warnw("csam local observation not saved; retrying at the next refresh", "source", source, "err", err)
		return nil
	}
	return fresh
}

// Flush synchronously persists any pending in-memory observations to
// csam_local_observations (called during graceful shutdown so newly-observed
// CSAM hashes survive restarts even if an earlier DB write transiently failed).
func (s *service) Flush(ctx context.Context) error {
	if s.pool == nil || s.pendingN.Load() == 0 {
		return nil
	}
	pool, err := s.pool.Get()
	if err != nil {
		return err
	}
	s.observeMu.Lock()
	defer s.observeMu.Unlock()
	s.pendingMu.RLock()
	hashes := make([][]byte, 0, len(s.pending))
	sources := make([]string, 0, len(s.pending))
	for dh, src := range s.pending {
		hashes = append(hashes, dh[:])
		sources = append(sources, src)
	}
	s.pendingMu.RUnlock()
	if len(hashes) == 0 {
		return nil
	}
	_, err = saveDoubleHashes(ctx, pool, hashes, sources)
	return err
}

// syncLocal writes the pending observations that are not saved yet and
// reads every saved one back. flushed lists the pending entries the
// returned rows are known to include.
func (s *service) syncLocal(ctx context.Context) (flushed, local [][DoubleHashLen]byte, err error) {
	if s.pool == nil {
		return nil, nil, nil
	}
	pool, err := s.pool.Get()
	if err != nil {
		return nil, nil, err
	}
	// The caller's deadline budgets the feed fetch. Waiting for the
	// database above, with its migrations at start, can outlast it, and
	// giving up here would leave remembered hashes out of the filter
	// until the next interval.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	s.observeMu.Lock()
	s.pendingMu.RLock()
	hashes := make([][]byte, 0, len(s.pending))
	sources := make([]string, 0, len(s.pending))
	for dh, source := range s.pending {
		flushed = append(flushed, dh)
		hashes = append(hashes, dh[:])
		sources = append(sources, source)
	}
	s.pendingMu.RUnlock()
	_, err = saveDoubleHashes(ctx, pool, hashes, sources)
	s.observeMu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	local, err = loadObservations(ctx, pool)
	if err != nil {
		return nil, nil, err
	}
	return flushed, local, nil
}

// Refresh polls every configured feed in parallel, builds a single
// new bloom filter from the union of all per-feed last-good caches,
// and atomically swaps it in.
//
// Per-feed errors are logged + counted but do not abort the refresh —
// feeds that succeed update their cache; feeds that fail retain their
// previous cache (if any). A feed that has never succeeded simply
// contributes nothing. The active bloom is rebuilt every refresh
// from the union of the cache, so the bloom filter never shrinks due
// to a transient feed outage.
//
// This instance's own observations are read from
// csam_local_observations into the same filter, with or without feeds.
// If they cannot be read, the last rows that were read stay in the
// filter and nothing leaves the pending set.
//
// Returns the first error seen, or nil. Caller's worker loop logs but
// does not bail on this error — the next interval retries.
func (s *service) Refresh(ctx context.Context) error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	feeds := make([]string, 0, len(s.cfg.FeedUrls))
	if s.cfg.Enabled {
		for _, u := range s.cfg.FeedUrls {
			if u != "" {
				feeds = append(feeds, u)
			}
		}
	}

	type feedResult struct {
		url     string
		entries [][DoubleHashLen]byte
		err     error
		took    time.Duration
	}
	results := make([]feedResult, len(feeds))
	var wg sync.WaitGroup
	for i, u := range feeds {
		wg.Add(1)
		go func(i int, u string) {
			defer wg.Done()
			t0 := time.Now()
			entries, err := s.fetchFeed(ctx, u)
			results[i] = feedResult{
				url:     u,
				entries: entries,
				err:     err,
				took:    time.Since(t0),
			}
		}(i, u)
	}
	wg.Wait()

	flushed, local, localErr := s.syncLocal(ctx)

	var firstErr error

	s.mu.Lock()
	if len(feeds) == 0 {
		// No feed is configured or feeds are off: drop what earlier ones loaded.
		s.lastGoodEntries = make(map[string][][DoubleHashLen]byte)
	}
	for _, r := range results {
		st := s.perFeed[r.url]
		st.URL = r.url
		now := time.Now()
		// Guard against silent feed wipe on HTTP 200 empty/comment-only responses
		// when a feed was previously populated.
		if r.err == nil && len(r.entries) == 0 && len(s.lastGoodEntries[r.url]) > 0 {
			r.err = fmt.Errorf("empty feed response refused (retaining %d cached entries)", len(s.lastGoodEntries[r.url]))
		}
		if r.err != nil {
			st.LastError = r.err.Error()
			st.LastErrorAt = now
			st.ConsecutiveErrs++
			if firstErr == nil {
				firstErr = fmt.Errorf("feed %s: %w", r.url, r.err)
			}
			if s.metrics != nil {
				s.metrics.FeedRefreshTotal.WithLabelValues(feedLabel(r.url), "error").Inc()
				s.metrics.FeedRefreshDurationSeconds.WithLabelValues(feedLabel(r.url)).Observe(r.took.Seconds())
			}
			cachedN := len(s.lastGoodEntries[r.url])
			s.logger.Warnw("csam blocklist feed refresh failed; retaining cached entries",
				"url", r.url, "err", r.err, "consecutive_errs", st.ConsecutiveErrs, "retained_entries", cachedN)
			// IMPORTANT: do NOT touch s.lastGoodEntries[r.url] — keep
			// the previous-good cache so the union bloom retains those
			// entries when rebuilt below. EntriesContributed reflects
			// the cached count, not zero, so the operator dashboard
			// shows the real protection coverage even during outages.
			st.EntriesContributed = cachedN
		} else {
			st.LastSuccessAt = now
			st.ConsecutiveErrs = 0
			st.LastError = ""
			st.EntriesContributed = len(r.entries)
			s.lastGoodEntries[r.url] = r.entries
			if s.metrics != nil {
				s.metrics.FeedRefreshTotal.WithLabelValues(feedLabel(r.url), "success").Inc()
				s.metrics.FeedRefreshDurationSeconds.WithLabelValues(feedLabel(r.url)).Observe(r.took.Seconds())
				s.metrics.FeedEntriesGauge.WithLabelValues(feedLabel(r.url)).Set(float64(len(r.entries)))
			}
		}
		s.perFeed[r.url] = st
	}
	s.lastRefreshAt = time.Now()
	localOnly := len(feeds) == 0 && len(s.lastGoodEntries) == 0
	if localErr != nil {
		s.logger.Warnw("csam local observations not loaded; keeping the previous ones", "err", localErr)
		wrappedLocal := fmt.Errorf("%w: %w", ErrLocalObservationsLoad, localErr)
		if firstErr == nil {
			firstErr = wrappedLocal
		} else {
			firstErr = errors.Join(firstErr, wrappedLocal)
		}
		if localOnly && len(s.lastGoodLocal) == 0 && s.hasLocalInActive {
			// Active bloom already holds all previously loaded local observations.
			s.mu.Unlock()
			return firstErr
		}
		flushed, local = nil, s.lastGoodLocal
	}
	if localOnly {
		s.lastGoodLocal = nil
	} else {
		s.lastGoodLocal = local
	}

	// Build the union bloom from EVERY feed's last-good cache (whether
	// the most recent attempt succeeded or failed). This is the core of
	// fix #2: failed feeds keep contributing their previously-loaded
	// entries until the next successful refresh replaces the cache.
	// Local observations only grow, so the filter is sized for the real
	// entry count once that passes the configured capacity.
	totalEntries := len(local)
	for _, entries := range s.lastGoodEntries {
		totalEntries += len(entries)
	}
	newBloom := bloom.NewWithEstimates(maxUint(s.cfg.BloomCapacity, maxUint(uint(totalEntries), 1)), s.cfg.BloomFalsePositiveRate)
	for _, entries := range s.lastGoodEntries {
		for _, e := range entries {
			newBloom.Add(e[:])
		}
	}
	localCount := len(local)
	if localCount > 0 {
		s.hasLocalInActive = true
		s.lastLocalCount = localCount
	}
	s.mu.Unlock()
	for _, e := range local {
		newBloom.Add(e[:])
	}

	s.active.Store(newBloom)
	s.entryCount.Store(int64(totalEntries))
	if s.metrics != nil {
		s.metrics.EntriesGauge.Set(float64(totalEntries))
		s.metrics.FeedEntriesGauge.WithLabelValues("local").Set(float64(localCount))
	}

	// The new filter holds these now. Entries Observe added during this
	// refresh are not in flushed and stay pending.
	s.pendingMu.Lock()
	for _, dh := range flushed {
		delete(s.pending, dh)
	}
	s.pendingN.Store(int64(len(s.pending)))
	s.pendingMu.Unlock()

	return firstErr
}

func (s *service) Enabled() bool { return true }

// HasLocalStore reports whether this manager is backed by PostgreSQL's
// csam_local_observations table and must load it before crawler traffic starts.
func (s *service) HasLocalStore() bool { return s.pool != nil }

func (s *service) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	pf := make(map[string]FeedStatus, len(s.perFeed))
	for k, v := range s.perFeed {
		pf[k] = v
	}
	return Snapshot{
		EntryCount:             int(s.entryCount.Load()),
		BloomCapacity:          int(s.cfg.BloomCapacity),
		BloomFalsePositiveRate: s.cfg.BloomFalsePositiveRate,
		LastRefreshAt:          s.lastRefreshAt,
		PerFeed:                pf,
	}
}

// Run is the periodic poll loop. Called from the fx worker hook;
// returns when ctx is cancelled.
//
// The fx OnStart hook (csamblocklistfx.provideRefreshWorker) does the
// FIRST refresh synchronously before launching this loop, so the
// dhtcrawler never sees an empty filter when traffic starts flowing.
// This loop only services the periodic refresh interval — it does
// NOT do an initial refresh on entry.
func (s *service) Run(ctx context.Context) {
	tick := s.cfg.FeedRefreshInterval
	if tick <= 0 {
		tick = 6 * time.Hour
	}
	retryWait := 30 * time.Second
	const maxRetryWait = 15 * time.Minute
	for {
		wait := tick
		if s.hasUnhealthyFeed() {
			wait = min(retryWait, tick)
		} else {
			retryWait = 30 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if err := s.Refresh(ctx); err != nil {
				if !errors.Is(err, context.Canceled) {
					s.logger.Warnw("csam blocklist periodic refresh had errors", "err", err)
				}
				retryWait = min(retryWait*2, maxRetryWait)
			} else {
				retryWait = 30 * time.Second
			}
		}
	}
}

func (s *service) hasUnhealthyFeed() bool {
	if !s.cfg.Enabled || len(s.cfg.FeedUrls) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, u := range s.cfg.FeedUrls {
		st, ok := s.perFeed[u]
		if !ok || st.LastSuccessAt.IsZero() || st.ConsecutiveErrs > 0 {
			return true
		}
	}
	return false
}

func maxUint(a uint, b uint) uint {
	if a > b {
		return a
	}
	return b
}
