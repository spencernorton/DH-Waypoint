package dhtcrawler

import (
	"context"
	"errors"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"time"

	anacrolixmetainfo "github.com/anacrolix/torrent/metainfo"

	"github.com/spencernorton/DH-Waypoint/internal/admission"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/contentfilter"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/ktable"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/metainforequester"
)

// maxMetaInfoPeerAttempts bounds serial BEP-9 fetch attempts per infohash so a
// long list of dead or firewalled peers cannot stall a metadata worker.
const maxMetaInfoPeerAttempts = 8

// errCsamBlocklistBlocked is returned by doRequestMetaInfo when the
// CSAM blocklist's defense-in-depth IsBlocked check rejects a hash
// at the network-egress site. Distinct sentinel so peerrep / banning
// logic can recognise this rejection without parsing the message.
var errCsamBlocklistBlocked = errors.New("csam blocklist: hash blocked, BEP-9 fetch refused")

// errBannedKeyword is returned by doRequestMetaInfo when fetched metadata
// matches the built-in banned-keyword list. Nothing of it is stored.
var errBannedKeyword = errors.New("csam blocklist: metadata matched a banned keyword, dropped before storage")

// errMetaInfoPeersExhausted is returned by doRequestMetaInfo when every
// attempted peer failed to deliver metadata (e.g., dial timeout or firewall).
var errMetaInfoPeersExhausted = errors.New("metainfo: all attempted peers failed")

func (c *crawler) runRequestMetaInfo(ctx context.Context) {
	_ = c.requestMetaInfo.Run(ctx, func(req infoHashWithPeers) {
		reqCtx := ctx
		if req.identity != nil {
			reqCtx = metainforequester.WithExpectedIdentity(reqCtx, *req.identity)
		}
		mi, reqErr := c.doRequestMetaInfo(reqCtx, req.infoHash, req.peers)
		if reqErr != nil {
			if len(req.directPeers) == 1 && errors.Is(reqErr, errMetaInfoPeersExhausted) {
				c.discovery.directOutcome(req.infoHash, req.directPeers[0], time.Now())
			}
			// When direct announce_peer peers all fail to serve metadata (e.g.,
			// firewalled announcer), fall back non-blockingly to get_peers with
			// directPeers cleared so other swarm peers can still yield metadata.
			if len(req.directPeers) > 0 && req.node.IsValid() && errors.Is(reqErr, errMetaInfoPeersExhausted) && c.getPeers != nil {
				fallback := req.nodeHasPeersForHash
				fallback.directPeers = nil
				select {
				case c.getPeers.In() <- fallback:
				default:
				}
			}
			return
		}

		received := time.Now()
		c.discovery.directOutcome(req.infoHash, netip.AddrPort{}, received)
		identityKind := "v1"
		if mi.Validated.Identities.V2 != nil {
			identityKind = "v2"
			if mi.Validated.Identities.V1 != nil {
				identityKind = "hybrid_v1"
				if mi.Validated.Identities.V2.WireID() == req.infoHash {
					identityKind = "hybrid_v2"
				}
			}
		}
		c.discovery.observe("metadata_identity", identityKind, 1)

		// Content filter — operator's English-only / format / NSFW
		// curation gate, runs before the torrent is even queued for
		// persistence. The filter is enabled+enforced via env
		// (CONTENT_FILTER_ENABLED, CONTENT_FILTER_ENFORCE), so
		// disabled deploys are pure no-ops here.
		//
		// Two contracts to keep here:
		//
		//   1. Gating on Enabled() short-circuits BOTH Decide() and
		//      metrics.Observe() so a disabled filter contributes
		//      nothing — not even examined_total / keep_total. The
		//      config doc on Enabled is explicit: "no metrics are
		//      emitted." (review finding, fixed.)
		//
		//   2. This is a PRE-CLASSIFIER hook. The CEL classifier
		//      hasn't run yet, so Input.Languages and
		//      Input.ContentType are empty here. We call
		//      DecideDeterministic so the deterministic ladder
		//      (script / extension / NSFW keyword / mp3-only)
		//      fires while skipping the LLM tier — calling
		//      Decide here would key off "Languages empty" as
		//      residual-cohort and burn cache / budget on every
		//      Latin-script title regardless of whether it's
		//      actually English. The LLM tier belongs at a
		//      post-classifier hook (separate follow-up MR).
		//      (review finding, fixed.)
		if c.contentFilter != nil && c.contentFilter.Enabled() {
			files := mi.Info.Files
			if mi.Info.HasV2() {
				files = mi.Validated.Files
			}
			fi := metaInfoToFilterInput(mi.Info.Name, files)
			d := c.contentFilter.DecideDeterministic(fi)
			if c.contentFilterMetrics != nil {
				c.contentFilterMetrics.Observe(d)
			}
			if !d.Allow {
				// Live drop: skip the persist queue entirely.
				return
			}
		}

		if c.admission != nil && c.admission.Enabled() {
			c.discovery.observe("admission", "submitted", 1)
			scrapeReq := req.nodeHasPeersForHash
			_ = c.admission.Submit(ctx, admission.IngestItem{
				ReceivedAt: received,
				Validated:  mi.Validated,
				Source:     "dht",
				OnAdmit: func(id protocol.InfoHash) {
					c.discovery.observe("admission", "admitted", 1)
					scrapeCopy := scrapeReq
					idCopy := id
					scrapeCopy.identity = &idCopy
					select {
					case c.scrape.In() <- scrapeCopy:
					default:
					}
				},
			})
			return
		}

		select {
		case <-ctx.Done():
		case c.persistTorrents.In() <- infoHashWithMetaInfo{
			nodeHasPeersForHash: req.nodeHasPeersForHash,
			validated:           mi.Validated,
		}:
		}
	})
}

// metaInfoToFilterInput projects the BEP-9 metainfo into the
// contentfilter.Input shape. Picks the "primary" file as the largest
// file by size (single-file torrents get that file directly).
//
// Why size, not first: a torrent like "Some Movie 2024 [1080p].mkv"
// might also include subtitles (.srt), info (.nfo), and a sample
// (.mp4) — the largest is the actual video. The filter cares about
// the largest-by-size file's extension as the "primary content
// type" signal.
func metaInfoToFilterInput(name string, files []anacrolixmetainfo.FileInfo) contentfilter.Input {
	allExtsSet := map[string]struct{}{}
	primaryExt := ""
	var primarySize int64

	addExt := func(path string) string {
		// path may be slash- or backslash-separated; tolerate both
		base := filepath.Base(strings.ReplaceAll(path, "\\", "/"))
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(base)), ".")
		if ext != "" {
			allExtsSet[ext] = struct{}{}
		}
		return ext
	}

	fileNames := make([]string, 0, len(files))
	if len(files) == 0 {
		// Single-file torrent — name is the filename itself.
		primaryExt = addExt(name)
		fileNames = append(fileNames, name)
	} else {
		for _, f := range files {
			path := filepath.Join(f.Path...)
			fileNames = append(fileNames, path)
			ext := addExt(path)
			if ext == "" {
				continue
			}
			if f.Length > primarySize {
				primarySize = f.Length
				primaryExt = ext
			}
		}
	}

	allExts := make([]string, 0, len(allExtsSet))
	for e := range allExtsSet {
		allExts = append(allExts, e)
	}

	return contentfilter.Input{
		Title:            name,
		PrimaryExtension: primaryExt,
		AllExtensions:    allExts,
		FileNames:        fileNames,
		// ContentType + Languages are intentionally empty here —
		// the classifier hasn't run yet. The post-classify hook (a
		// separate, future MR) populates those.
	}
}

func (c *crawler) doRequestMetaInfo(
	ctx context.Context,
	hash protocol.ID,
	peers []netip.AddrPort,
) (metainforequester.Response, error) {
	if c.namePolicy.ExcludesHash(protocol.InfoHashV1(hash)) {
		d := c.namePolicy.Evaluate(protocol.InfoHashV1(hash), "")
		c.namePolicy.Observe("crawler_acquisition", d)
		return metainforequester.Response{}, namepolicy.ErrExcluded
	}
	// Defense-in-depth: even though discovery and triage already ran the
	// CSAM blocklist check, re-check at the point of network egress.
	// Triage and request_meta_info are decoupled by channels — a feed
	// refresh or local observation between them could add the hash after
	// triage cleared it. The lookup is a single bloom-test, O(1), no
	// allocation, and intentionally writes no raw infohash to PostgreSQL
	// verdicts. See issue #494.
	if csamblocklist.IsBlockedPrefetch(c.csamBlocklist, protocol.InfoHashV1(hash)) {
		c.discovery.observe("metainfo", "csam_blocked", 1)
		return metainforequester.Response{}, errCsamBlocklistBlocked
	}

	// Deduplicate, rank by peer reliability score (preserving input order on
	// ties), and cap at maxMetaInfoPeerAttempts.
	orderedPeers := c.discovery.OrderPeers(peers, maxMetaInfoPeerAttempts)
	if len(orderedPeers) == 0 {
		return metainforequester.Response{}, errMetaInfoPeersExhausted
	}

	parallel := c.metaInfoParallel
	if parallel <= 1 || len(orderedPeers) == 1 {
		var errs []error
		for _, p := range orderedPeers {
			if ctx.Err() != nil {
				errs = append(errs, ctx.Err())
				break
			}
			res, reqErr := c.metainfoRequester.Request(ctx, hash, p)
			if reqErr != nil {
				if errors.Is(reqErr, metainforequester.ErrCSAMBlocked) {
					c.discovery.observe("metainfo", "csam_blocked", 1)
					return metainforequester.Response{}, errCsamBlocklistBlocked
				}
				c.discovery.RecordMetaOutcome(p, false)
				errs = append(errs, reqErr)
				continue
			}
			c.discovery.RecordMetaOutcome(p, true)
			if vErr := c.validateFetchedMetaInfo(ctx, hash, res); vErr != nil {
				c.discovery.observe("metainfo", "policy_drop", 1)
				return metainforequester.Response{}, vErr
			}
			c.discovery.observe("metainfo", "ok", 1)
			return res, nil
		}
		if ctx.Err() != nil {
			return metainforequester.Response{}, errors.Join(errs...)
		}
		c.discovery.observe("metainfo", "peers_exhausted", 1)
		return metainforequester.Response{}, errors.Join(append([]error{errMetaInfoPeersExhausted}, errs...)...)
	}

	// Bounded parallel hedged metadata fetch: race up to parallel peers at a
	// time so dead/firewalled peers cannot stall a metadata worker serially.
	raceCtx, raceCancel := context.WithCancel(ctx)
	defer raceCancel()

	type fetchAttempt struct {
		res metainforequester.Response
		err error
	}
	peerCh := make(chan netip.AddrPort, len(orderedPeers))
	for _, p := range orderedPeers {
		peerCh <- p
	}
	close(peerCh)

	workers := min(parallel, len(orderedPeers))
	resCh := make(chan fetchAttempt, workers)
	var errMu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range peerCh {
				if raceCtx.Err() != nil {
					return
				}
				res, reqErr := c.metainfoRequester.Request(raceCtx, hash, p)
				if reqErr != nil {
					if errors.Is(reqErr, metainforequester.ErrCSAMBlocked) {
						errMu.Lock()
						errs = append(errs, errCsamBlocklistBlocked)
						errMu.Unlock()
						raceCancel()
						return
					}
					if raceCtx.Err() == nil {
						c.discovery.RecordMetaOutcome(p, false)
						errMu.Lock()
						errs = append(errs, reqErr)
						errMu.Unlock()
					}
					continue
				}
				c.discovery.RecordMetaOutcome(p, true)
				select {
				case resCh <- fetchAttempt{res: res}:
					raceCancel()
				default:
				}
				return
			}
		}()
	}

	go func() {
		wg.Wait()
		close(resCh)
	}()

	if win, ok := <-resCh; ok {
		if vErr := c.validateFetchedMetaInfo(ctx, hash, win.res); vErr != nil {
			c.discovery.observe("metainfo", "policy_drop", 1)
			return metainforequester.Response{}, vErr
		}
		c.discovery.observe("metainfo", "ok", 1)
		return win.res, nil
	}
	errMu.Lock()
	all := append([]error(nil), errs...)
	errMu.Unlock()
	for _, e := range all {
		if errors.Is(e, errCsamBlocklistBlocked) {
			c.discovery.observe("metainfo", "csam_blocked", 1)
			return metainforequester.Response{}, errCsamBlocklistBlocked
		}
	}
	if ctx.Err() != nil {
		return metainforequester.Response{}, errors.Join(append(all, ctx.Err())...)
	}
	c.discovery.observe("metainfo", "peers_exhausted", 1)
	return metainforequester.Response{}, errors.Join(append([]error{errMetaInfoPeersExhausted}, all...)...)
}

func (c *crawler) putNegCache(reason negcache.Reason, wireHash protocol.ID, identities []protocol.InfoHash) {
	if c.negCache == nil || reason == negcache.ReasonNone {
		return
	}
	now := time.Now()
	wireV1 := protocol.InfoHashV1(wireHash)
	c.negCache.Put(wireV1, reason, 0, now)
	for _, id := range identities {
		if id != wireV1 {
			c.negCache.Put(id, reason, 0, now)
		}
	}
}

func (c *crawler) validateFetchedMetaInfo(
	ctx context.Context,
	hash protocol.ID,
	res metainforequester.Response,
) error {
	identity := res.Validated.Identities.Canonical()
	if res.Validated.Identities.V1 == nil && res.Validated.Identities.V2 == nil {
		return errors.New("requester returned no verified torrent identity")
	}
	var identities []protocol.InfoHash
	for _, h := range []*protocol.InfoHash{res.Validated.Identities.V1, res.Validated.Identities.V2} {
		if h != nil {
			identities = append(identities, *h)
		}
	}
	wireHash := protocol.InfoHashV1(hash)
	expanded := csamblocklist.ExpandIdentities(res.Validated.Identities, wireHash)
	dropKTableHashes := func() {
		if c.kTable == nil {
			return
		}
		for _, h := range expanded {
			c.kTable.BatchCommand(ktable.DropHash{ID: h.WireID(), Reason: errCsamBlocklistBlocked})
		}
	}
	if c.csamBlocklist != nil {
		for _, h := range expanded {
			if c.csamBlocklist.IsBlocked(h) {
				// Persist the wire alias locally (never POSTed upstream) so
				// subsequent DHT discoveries of a v2-only/hybrid feed entry
				// are blocked pre-fetch across restarts, and never write
				// ReasonCSAM to negcache.bin.
				c.csamBlocklist.Observe(ctx, "crawler_wire_alias", expanded...)
				dropKTableHashes()
				return errCsamBlocklistBlocked
			}
		}
	}
	// The built-in banned-keyword list MUST run BEFORE namePolicy so CSAM
	// torrents whose titles also fail namePolicy (e.g. CJK/Cyrillic/adult
	// terms) are still permanently observed in csam_local_observations and
	// blocked pre-fetch on future DHT discoveries.
	banned := csamblocklist.MatchesBannedKeyword(model.TorrentFromMetadata(res.Validated, "dht", false, metainfo.MaxFilesCount))
	if !banned && uint(len(res.Validated.Files)) > c.saveFilesThreshold {
		// Only the first files are stored. The processor's rule sees
		// that shorter list, where other paths sit side by side.
		banned = csamblocklist.MatchesBannedKeyword(model.TorrentFromMetadata(res.Validated, "dht", false, c.saveFilesThreshold))
	}
	if banned {
		if c.csamBlocklist != nil {
			c.csamBlocklist.Observe(ctx, "crawler", expanded...)
		}
		dropKTableHashes()
		return errBannedKeyword
	}
	for _, h := range identities {
		if c.namePolicy.ExcludesHash(h) {
			c.putNegCache(negcache.ReasonNamePolicy, hash, identities)
			return namepolicy.ErrExcluded
		}
	}
	decision := c.namePolicy.Evaluate(identity, res.Info.BestName())
	if !decision.Eligible {
		c.namePolicy.Observe("crawler_acquisition", decision)
		c.putNegCache(negcache.ReasonNamePolicy, hash, identities)
		return namepolicy.ErrExcluded
	}
	// Discovery triage knows only the 160-bit wire key. Recheck complete
	// verified identities so a pure-v2 block or either hybrid side cannot
	// be bypassed by entering through the other wire key.
	if c.blockingManager != nil {
		kept, err := c.blockingManager.Filter(ctx, identities)
		if err != nil {
			return err
		}
		if len(kept) != len(identities) {
			c.putNegCache(negcache.ReasonScopeExcluded, hash, identities)
			return namepolicy.ErrExcluded
		}
	}
	if c.banningChecker != nil {
		if banErr := c.banningChecker.Check(res.Info); banErr != nil {
			// Remember the rejection via blockingManager (one-way bloom) and
			// keyed negcache without writing raw infohashes to PostgreSQL verdicts.
			if c.blockingManager != nil {
				c.blockingManager.Ignore(expanded)
			}
			c.putNegCache(negcache.ReasonScopeExcluded, hash, identities)
			return banErr
		}
	}
	return nil
}
