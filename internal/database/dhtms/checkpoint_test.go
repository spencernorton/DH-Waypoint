package dhtms

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/stretchr/testify/require"
)

func TestSyncOnceVerifiedCheckpointRecoveryAndFailClosedGuards(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	policy, err := serving.NewPolicy(serving.Config{
		ExcludeAdult:                    true,
		RequireEnglishMainAudio:         true,
		RequiredProcessor:               "armiger-ultra",
		RequiredProcessorArtifactDigest: strings.Repeat("a", 64),
	}, []string{"porn"}, []string{"mkv"})
	require.NoError(t, err)

	db := newFakeSyncDB()
	h1, _ := hex.DecodeString(strings.Repeat("11", 20))
	h2, _ := hex.DecodeString(strings.Repeat("22", 20))
	nowUnix := time.Now().Unix()
	db.torrents = []fakeTorrentEntry{
		{InfoHash: h1, Name: "Synthetic.One.2025.1080p.mkv", BaseOK: true, PubOK: true, Size: 1_000_000_000, PublishedAt: nowUnix, CreatedAt: nowUnix},
		{InfoHash: h2, Name: "Synthetic.Two.2025.1080p.mkv", BaseOK: true, PubOK: true, Size: 2_000_000_000, PublishedAt: nowUnix, CreatedAt: nowUnix},
	}

	var buildCalls atomic.Int32
	var policyBatchCalls atomic.Int32
	var leaseCalls atomic.Int32
	var genID atomic.Uint64
	var numDocs atomic.Int64
	var leaseActive atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(HealthResponse{
				Status:       "ok",
				GenerationID: genID.Load(),
				NumDocs:      int(numDocs.Load()),
				PGLSN:        20,
				LeaseActive:  leaseActive.Load(),
			})
		case "/v1/generation/build":
			_, _ = io.Copy(io.Discard, r.Body)
			buildCalls.Add(1)
			g := genID.Add(1)
			numDocs.Store(int64(len(db.torrents)))
			leaseActive.Store(true)
			_ = json.NewEncoder(w).Encode(BuildGenerationResponse{
				OK:           true,
				GenerationID: g,
				NumDocs:      len(db.torrents),
				PGLSN:        25,
			})
		case "/v1/policy/batch":
			policyBatchCalls.Add(1)
			_ = json.NewEncoder(w).Encode(PolicyBatchResponse{Applied: 1, PGLSN: 30})
		case "/v1/policy/lease":
			leaseCalls.Add(1)
			leaseActive.Store(true)
			_ = json.NewEncoder(w).Encode(PolicyLeaseResponse{OK: true, PGLSN: 31})
		case "/v1/hash/lookup":
			docID := uint32(1)
			_ = json.NewEncoder(w).Encode(HashLookupResponse{Found: true, DocID: &docID})
		case "/v1/sync/resolve":
			docID := uint32(1)
			_ = json.NewEncoder(w).Encode(SyncResolveResponse{Docs: map[string]*uint32{hex.EncodeToString(h2): &docID}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, err := NewClient(Config{Endpoint: srv.URL, Timeout: 5 * time.Second})
	require.NoError(t, err)
	cfg := Config{SyncInterval: time.Second, LeaseTTL: 60 * time.Second, RebuildDebounce: time.Hour}

	// 1. Initial boot builds generation 1 and persists verified checkpoint in key_values.
	s1 := newSyncerWithDB(db, cli, policy, cfg, NewMetrics(), nil)
	require.NoError(t, s1.SyncOnce(ctx))
	require.Equal(t, int32(1), buildCalls.Load())
	require.Contains(t, db.kv, syncCheckpointKey)

	// 2. Simulate routine process restart with a pending revocation in dhtms_outbox
	//    while dh-tmsd retains generation 1 on disk (lease initially closed).
	leaseActive.Store(false)
	db.torrents[1].PubOK = false
	db.outbox = append(db.outbox, fakeOutboxEntry{Seq: 101, Op: "policy", InfoHash: h2})

	cli2, err := NewClient(Config{Endpoint: srv.URL, Timeout: 5 * time.Second})
	require.NoError(t, err)
	cli2.AwaitPolicyBuild()
	s2 := newSyncerWithDB(db, cli2, policy, cfg, NewMetrics(), nil)
	require.NoError(t, s2.SyncOnce(ctx))

	require.Equal(t, int32(1), buildCalls.Load(), "routine restart with verified checkpoint must NOT trigger FullBuild")
	require.GreaterOrEqual(t, policyBatchCalls.Load(), int32(1), "pending outbox revocation must replay before lease renewal")
	require.GreaterOrEqual(t, leaseCalls.Load(), int32(1), "lease must be renewed after outbox catchup")
	require.Empty(t, db.outbox, "replayed outbox row must be pruned")
	require.False(t, cli2.IsAwaitingPolicyBuild(), "audio policy fence must clear after verified catchup")

	// 3. Policy change across restart MUST fail closed and trigger FullBuild.
	policyChanged, err := serving.NewPolicy(serving.Config{
		ExcludeAdult:                    false,
		RequireEnglishMainAudio:         true,
		RequiredProcessor:               "armiger-ultra",
		RequiredProcessorArtifactDigest: strings.Repeat("a", 64),
	}, []string{"porn"}, []string{"mkv"})
	require.NoError(t, err)
	s3 := newSyncerWithDB(db, cli2, policyChanged, cfg, NewMetrics(), nil)
	require.NoError(t, s3.SyncOnce(ctx))
	require.Equal(t, int32(2), buildCalls.Load(), "serving policy change must invalidate checkpoint and rebuild")

	// 4. Processor registry signature change across restart MUST fail closed and trigger FullBuild.
	db.registrySig = "2:shadow:active:digest-v2"
	s4 := newSyncerWithDB(db, cli2, policyChanged, cfg, NewMetrics(), nil)
	require.NoError(t, s4.SyncOnce(ctx))
	require.Equal(t, int32(3), buildCalls.Load(), "processor registry change must invalidate checkpoint and rebuild")

	// 5. Doc count mismatch on dh-tmsd MUST fail closed and trigger FullBuild.
	numDocs.Store(999)
	s5 := newSyncerWithDB(db, cli2, policyChanged, cfg, NewMetrics(), nil)
	require.NoError(t, s5.SyncOnce(ctx))
	require.Equal(t, int32(4), buildCalls.Load(), "dh-tmsd doc count mismatch must invalidate checkpoint and rebuild")
}
