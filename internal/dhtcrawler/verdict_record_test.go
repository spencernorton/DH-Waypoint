package dhtcrawler

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/spencernorton/DH-Waypoint/internal/blocking"
	"github.com/spencernorton/DH-Waypoint/internal/concurrency"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist/csamblocklisttest"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/ktable"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/banning"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/metainforequester"
	"github.com/spencernorton/DH-Waypoint/internal/verdicts"
	"github.com/stretchr/testify/require"
)

type noopBlocking struct{ blocking.Manager }

func (noopBlocking) Filter(_ context.Context, hs []protocol.InfoHash) ([]protocol.InfoHash, error) {
	return hs, nil
}

func (noopBlocking) Ignore([]protocol.InfoHash) {}

// Pre-fetch CSAM blocks at discovery, triage, get_peers, scrape (v1 and v2),
// and BEP-9 egress must refuse network contact, increment prefetch_blocks_total,
// and NEVER write raw infohashes to PostgreSQL verdicts.
func TestCsamPrefetchGatesBlockWithoutNetworkOrRawHashVerdict(t *testing.T) {
	metrics := csamblocklist.NewMetrics()
	mgr := csamblocklist.New(csamblocklist.NewDefaultConfig(), nil, metrics, nil, nil)
	blockedID := protocol.ID{0x42, 0x01, 0x02}
	blockedHash := protocol.InfoHashV1(blockedID)
	mgr.Observe(context.Background(), "crawler", blockedHash)

	v2OnlyHash := protocol.InfoHashV2([32]byte{0x77, 0x66, 0x55, 31: 0x99})
	v2WireID := v2OnlyHash.WireID()
	mgr.Observe(context.Background(), "crawler", v2OnlyHash)

	verdictStoreCalls := 0
	failVerdicts := verdicts.NewStore(lazy.New(func() (*pgxpool.Pool, error) {
		verdictStoreCalls++
		t.Fatal("pre-fetch CSAM reject must never touch verdicts store with raw infohash")
		return nil, nil
	}))

	// c.client and c.metainfoRequester are nil: any network dispatch would panic.
	triageCh := concurrency.NewBatchingChannel[nodeHasPeersForHash](1, 1, 50*time.Millisecond)
	c := &crawler{
		csamBlocklist:   mgr,
		blockingManager: noopBlocking{},
		verdicts:        failVerdicts,
		infoHashTriage:  triageCh,
	}

	require.False(t, c.acceptDiscoveredHash(blockedID, time.Now()), "discovery must reject blocked hash")

	peer := netip.MustParseAddrPort("203.0.113.10:6881")
	_, err := c.requestPeersForHash(context.Background(), nodeHasPeersForHash{infoHash: blockedID, node: peer})
	require.ErrorIs(t, err, errCsamBlocklistBlocked)

	// get_peers must also block when only the full 32-byte v2 identity is blocked.
	_, err = c.requestPeersForHash(context.Background(), nodeHasPeersForHash{
		infoHash: v2WireID,
		node:     peer,
		identity: &v2OnlyHash,
	})
	require.ErrorIs(t, err, errCsamBlocklistBlocked)

	_, err = c.requestScrape(context.Background(), nodeHasPeersForHash{infoHash: blockedID, node: peer})
	require.ErrorIs(t, err, errCsamBlocklistBlocked)

	// Scrape must also block when only the full 32-byte v2 identity is blocked.
	_, err = c.requestScrape(context.Background(), nodeHasPeersForHash{
		infoHash: v2WireID,
		node:     peer,
		identity: &v2OnlyHash,
	})
	require.ErrorIs(t, err, errCsamBlocklistBlocked)

	_, err = c.doRequestMetaInfo(context.Background(), blockedID, []netip.AddrPort{peer})
	require.ErrorIs(t, err, errCsamBlocklistBlocked)

	// Exercise runInfoHashTriage directly: blocked hash must be filtered out
	// before DB/verdict queries and without writing any raw-hash CSAM verdict.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.runInfoHashTriage(ctx)
	}()
	triageCh.In() <- nodeHasPeersForHash{infoHash: blockedID, node: peer}
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(metrics.PrefetchBlocksTotal) == 7
	}, 2*time.Second, 10*time.Millisecond)
	cancel()
	<-done

	require.Zero(t, verdictStoreCalls)
	require.Equal(t, float64(7), testutil.ToFloat64(metrics.PrefetchBlocksTotal))
}

func TestValidateFetchedMetaInfo_V2CsamBlockObservesWireAliasWithoutNegCacheResidue(t *testing.T) {
	metrics := csamblocklist.NewMetrics()
	mgr := csamblocklist.New(csamblocklist.NewDefaultConfig(), nil, metrics, nil, nil)
	v2Hash := protocol.InfoHashV2([32]byte{0x51, 0x52, 0x53, 31: 0x54})
	wireID := v2Hash.WireID()
	mgr.Observe(context.Background(), "crawler", v2Hash)

	nc, err := negcache.Open(negcache.Config{Enabled: true, MaxEntries: 1024}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, nc.Close()) }()

	c := &crawler{
		csamBlocklist: mgr,
		negCache:      nc,
	}
	res := metainforequester.Response{
		Info: metainfo.Info{Name: "Synthetic.Allowed.Name.mkv"},
		Validated: metainfo.ValidatedInfo{
			Info:       metainfo.Info{Name: "Synthetic.Allowed.Name.mkv"},
			Identities: protocol.TorrentIdentities{V2: &v2Hash},
		},
	}

	err = c.validateFetchedMetaInfo(context.Background(), wireID, res)
	require.ErrorIs(t, err, errCsamBlocklistBlocked)
	// Post-fetch identity re-check must not inflate PrefetchBlocksTotal.
	require.Equal(t, float64(0), testutil.ToFloat64(metrics.PrefetchBlocksTotal))
	// The 20-byte DHT wire alias must now be permanently blocked in csamblocklist.
	require.True(t, mgr.IsBlocked(protocol.InfoHashV1(wireID)))
	// ReasonCSAM must NEVER be persisted in negcache.bin.
	now := time.Now().Add(time.Second)
	_, hit := nc.Contains(protocol.InfoHashV1(wireID), now)
	require.False(t, hit)
	_, v2Hit := nc.Contains(v2Hash, now)
	require.False(t, v2Hit)
}

// Banned-keyword checks MUST run BEFORE namePolicy so CSAM torrents with
// non-Latin/CJK/adult titles are still permanently observed in csamblocklist
// and evicted from kTable rather than silently short-circuited by namePolicy.
func TestValidateFetchedMetaInfo_BannedKeywordRunsBeforeNamePolicyAndDropsKTable(t *testing.T) {
	mgr := csamblocklist.New(csamblocklist.NewDefaultConfig(), nil, csamblocklist.NewMetrics(), nil, nil)
	origin := protocol.RandomNodeID()
	kt, err := ktable.New(ktable.Params{
		Identity: lazy.New(func() (protocol.NodeIdentity, error) {
			return protocol.NodeIdentity{ID: origin}, nil
		}),
	}).Table.Get()
	require.NoError(t, err)

	wireID := protocol.ID{0xaa, 0xbb, 0xcc}
	v1Hash := protocol.InfoHashV1(wireID)
	kt.PutHash(wireID, []ktable.HashPeer{{Addr: netip.MustParseAddrPort("203.0.113.20:6881")}})
	require.True(t, kt.GetHashOrClosestNodes(wireID).Found)

	np, err := namepolicy.New(namepolicy.Config{Enabled: true})
	require.NoError(t, err)
	// Title combines CJK characters (rejected by namePolicy) with a built-in banned keyword.
	title := "中文测试 " + csamblocklisttest.BannedName() + ".mkv"
	require.False(t, np.Evaluate(v1Hash, title).Eligible, "sanity: title must be rejected by namePolicy")

	c := &crawler{
		csamBlocklist: mgr,
		namePolicy:    np,
		kTable:        kt,
	}
	res := metainforequester.Response{
		Info: metainfo.Info{Name: title, Length: 4096},
		Validated: metainfo.ValidatedInfo{
			Info:       metainfo.Info{Name: title, Length: 4096},
			Identities: protocol.TorrentIdentities{V1: &v1Hash},
		},
	}

	err = c.validateFetchedMetaInfo(context.Background(), wireID, res)
	require.ErrorIs(t, err, errBannedKeyword)
	require.True(t, mgr.IsBlocked(v1Hash), "banned keyword must be observed even when namePolicy would reject the title")
	require.False(t, kt.GetHashOrClosestNodes(wireID).Found, "matched CSAM hash must be dropped from kTable")
}

// Ban-check failures (e.g., tiny size / invalid UTF-8 / empty name) must NEVER
// write raw infohashes to PostgreSQL verdicts.
func TestValidateFetchedMetaInfo_BanCheckRejectNeverWritesRawHashVerdict(t *testing.T) {
	failVerdicts := verdicts.NewStore(lazy.New(func() (*pgxpool.Pool, error) {
		t.Fatal("ban-check rejection must never touch verdicts store with raw infohash")
		return nil, nil
	}))
	wireID := protocol.ID{0xdd, 0xee, 0xff}
	v1Hash := protocol.InfoHashV1(wireID)
	c := &crawler{
		blockingManager: noopBlocking{},
		banningChecker:  banning.New(banning.Params{}).Checker,
		verdicts:        failVerdicts,
	}
	res := metainforequester.Response{
		Info: metainfo.Info{Name: "Synthetic.Tiny.File.txt", Length: 12},
		Validated: metainfo.ValidatedInfo{
			Info:       metainfo.Info{Name: "Synthetic.Tiny.File.txt", Length: 12},
			Identities: protocol.TorrentIdentities{V1: &v1Hash},
		},
	}

	err := c.validateFetchedMetaInfo(context.Background(), wireID, res)
	require.ErrorContains(t, err, "size too small")
}
