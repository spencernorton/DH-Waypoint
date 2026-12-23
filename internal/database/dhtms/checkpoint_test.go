package dhtms

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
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
	var healthLSN atomic.Uint64
	var healthWALLSN atomic.Uint64
	var leaseExpireCalls atomic.Int32
	var expireLSN atomic.Uint64 // the first since the last reset
	healthLSN.Store(25)
	healthWALLSN.Store(25)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			wal := healthWALLSN.Load()
			_ = json.NewEncoder(w).Encode(HealthResponse{
				Status:       "ok",
				GenerationID: genID.Load(),
				NumDocs:      int(numDocs.Load()),
				PGLSN:        healthLSN.Load(),
				PolicyWALLSN: &wal,
				LeaseActive:  leaseActive.Load(),
			})
		case "/v1/generation/build":
			_, _ = io.Copy(io.Discard, r.Body)
			buildCalls.Add(1)
			g := genID.Add(1)
			numDocs.Store(int64(len(db.torrents)))
			leaseActive.Store(true)
			healthLSN.Store(25)
			healthWALLSN.Store(25)
			_ = json.NewEncoder(w).Encode(BuildGenerationResponse{
				OK:           true,
				GenerationID: g,
				NumDocs:      len(db.torrents),
				PGLSN:        25,
			})
		case "/v1/policy/batch":
			var req PolicyBatchRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			policyBatchCalls.Add(1)
			lsn := req.PGLSN
			if lsn == 0 {
				lsn = 30
			}
			// Real dh-tmsd advances durable policy_wal_lsn on PolicyBatch WITHOUT
			// advancing the lease LSN until PolicyLease runs.
			healthWALLSN.Store(lsn)
			_ = json.NewEncoder(w).Encode(PolicyBatchResponse{Applied: 1, PGLSN: lsn})
		case "/v1/policy/lease":
			var req PolicyLeaseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			leaseCalls.Add(1)
			if req.TTLMS == 0 {
				leaseExpireCalls.Add(1)
				expireLSN.CompareAndSwap(0, req.PGLSN)
				leaseActive.Store(false)
			} else {
				leaseActive.Store(true)
				if req.PGLSN > healthLSN.Load() {
					healthLSN.Store(req.PGLSN)
				}
			}
			_ = json.NewEncoder(w).Encode(PolicyLeaseResponse{OK: true, PGLSN: healthLSN.Load()})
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

	// 6. Policy WAL rollback (including explicit policy_wal_lsn=0 with high lease PGLSN)
	//    on cold boot MUST immediately expire the daemon's active lease AND trigger FullBuild.
	zero := uint64(0)
	require.Equal(t, uint64(0), (&HealthResponse{PGLSN: 999, PolicyWALLSN: &zero}).EffectivePolicyWALLSN(),
		"explicit policy_wal_lsn=0 must never fall back to inflated lease PGLSN")
	beforeColdExpires := leaseExpireCalls.Load()
	leaseActive.Store(true)
	healthWALLSN.Store(0)
	healthLSN.Store(999)
	s6 := newSyncerWithDB(db, cli2, policyChanged, cfg, NewMetrics(), nil)
	require.NoError(t, s6.SyncOnce(ctx))
	require.Greater(t, leaseExpireCalls.Load(), beforeColdExpires,
		"cold-boot checkpoint rollback must immediately expire active default lease before rebuilding")
	require.Equal(t, int32(5), buildCalls.Load(), "policy WAL rollback below checkpoint LSN must fail closed and rebuild")

	// 7. Name-policy hash exclusion changes while keeping Enabled=true MUST change
	//    Policy.Fingerprint() and invalidate the checkpoint.
	np1, err := namepolicy.New(namepolicy.Config{Enabled: true, ExcludedInfoHashes: []string{strings.Repeat("11", 20)}})
	require.NoError(t, err)
	np2, err := namepolicy.New(namepolicy.Config{Enabled: true, ExcludedInfoHashes: []string{strings.Repeat("22", 20)}})
	require.NoError(t, err)
	polNP1, err := serving.NewPolicy(serving.Config{ExcludeAdult: true}, []string{"porn"}, []string{"mkv"}, np1)
	require.NoError(t, err)
	polNP2, err := serving.NewPolicy(serving.Config{ExcludeAdult: true}, []string{"porn"}, []string{"mkv"}, np2)
	require.NoError(t, err)
	require.NotEqual(t, polNP1.Fingerprint(), polNP2.Fingerprint(), "changing namepolicy excluded hashes must change serving.Policy.Fingerprint")

	// 8. PendingRebuild persisted across restart when catalog_delete arrived during debounce,
	//    AND checkpoint write failure MUST abort before deleting outbox rows, AND retry MUST
	//    persist pendingRebuild + preserve original PendingRebuildSince timestamp.
	s7 := newSyncerWithDB(db, cli2, polNP1, cfg, NewMetrics(), nil)
	require.NoError(t, s7.SyncOnce(ctx))
	buildsBeforeDelete := buildCalls.Load()
	db.mu.Lock()
	db.checkpointExecErr = errors.New("simulated kv write failure")
	db.outbox = append(db.outbox, fakeOutboxEntry{Seq: 201, Op: "catalog_delete"})
	db.mu.Unlock()
	err = s7.SyncOnce(ctx)
	require.Error(t, err, "checkpoint persistence failure must fail SyncOnce before deleting outbox")
	db.mu.Lock()
	require.Len(t, db.outbox, 1, "outbox row must NOT be deleted when checkpoint persistence fails")
	db.checkpointExecErr = nil
	db.mu.Unlock()

	// Retry: s7.pendingRebuild is ALREADY true in memory from the failed attempt,
	// yet retry MUST still persist PendingRebuild=true before deleting seq 201.
	origRebuildSince := s7.firstNewHashAt
	require.False(t, origRebuildSince.IsZero())
	require.NoError(t, s7.SyncOnce(ctx))
	db.mu.Lock()
	require.Empty(t, db.outbox, "outbox row should be deleted once checkpoint write succeeds")
	db.mu.Unlock()

	time.Sleep(15 * time.Millisecond)
	s8 := newSyncerWithDB(db, cli2, polNP1, cfg, NewMetrics(), nil)
	require.NoError(t, s8.SyncOnce(ctx))
	require.Equal(t, buildsBeforeDelete, buildCalls.Load(), "recovered without immediate rebuild during debounce")
	require.True(t, s8.pendingRebuild, "recovered syncer must retain pendingRebuild across restart")
	require.WithinDuration(t, origRebuildSince, s8.firstNewHashAt, 2*time.Millisecond,
		"recovered syncer must restore original PendingRebuildSince instead of resetting debounce timer")

	// 9. A durable PolicyBatch whose WAL LSN advances while lease PGLSN lags behind
	//    must NOT trigger a spurious full rebuild on the next SyncOnce.
	s8.lastDurablePolicyLSN = 40
	healthWALLSN.Store(40)
	healthLSN.Store(25)
	require.NoError(t, s8.SyncOnce(ctx))
	require.Equal(t, buildsBeforeDelete, buildCalls.Load(),
		"intact policy_wal_lsn with lagging lease pg_lsn must not trigger a spurious rebuild")

	// 10. Standalone dh-tmsd restart with a truncated policy WAL (same generation_id,
	//     regressed health.PolicyWALLSN) MUST immediately expire the active lease using
	//     health.PGLSN (never inflating it) AND trigger FullBuild fail-closed.
	beforeExpires := leaseExpireCalls.Load()
	expireLSN.Store(0)
	healthWALLSN.Store(1)
	healthLSN.Store(2)
	require.NoError(t, s8.SyncOnce(ctx))
	require.Greater(t, leaseExpireCalls.Load(), beforeExpires,
		"detected WAL rollback must immediately expire the daemon's active lease before rebuilding")
	require.Equal(t, uint64(2), expireLSN.Load(),
		"rollback lease expiry must use health.PGLSN instead of inflating it")
	require.Equal(t, buildsBeforeDelete+1, buildCalls.Load(),
		"bootstrapped syncer must detect standalone dh-tmsd policy WAL rollback and rebuild")

	// 11. Changing namepolicy hash exclusions on next restart forces FullBuild.
	s9 := newSyncerWithDB(db, cli2, polNP2, cfg, NewMetrics(), nil)
	require.NoError(t, s9.SyncOnce(ctx))
	require.Equal(t, buildsBeforeDelete+2, buildCalls.Load(), "namepolicy excluded-hash change must invalidate checkpoint and rebuild")
}
