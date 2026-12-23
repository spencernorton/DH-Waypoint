package dhtms

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/stretchr/testify/require"
)

type fakeRow struct {
	vals []any
	err  error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return scanFakeValues(r.vals, dest)
}

type fakeRows struct {
	rows [][]any
	idx  int
	err  error
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return r.err }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("") }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *fakeRows) Scan(dest ...any) error {
	return scanFakeValues(r.rows[r.idx-1], dest)
}
func (r *fakeRows) Values() ([]any, error) { return r.rows[r.idx-1], nil }
func (r *fakeRows) RawValues() [][]byte    { return nil }
func (r *fakeRows) Conn() *pgx.Conn        { return nil }

func scanFakeValues(src []any, dest []any) error {
	if len(src) != len(dest) {
		return fmt.Errorf("fake scan column count mismatch: have %d values, want %d dests", len(src), len(dest))
	}
	for i := range src {
		dv := reflect.ValueOf(dest[i])
		if dv.Kind() != reflect.Ptr || dv.IsNil() {
			return fmt.Errorf("fake scan dest[%d] is not a non-nil pointer", i)
		}
		if src[i] == nil {
			dv.Elem().Set(reflect.Zero(dv.Elem().Type()))
			continue
		}
		sv := reflect.ValueOf(src[i])
		if sv.Type().AssignableTo(dv.Elem().Type()) {
			dv.Elem().Set(sv)
		} else if sv.Type().ConvertibleTo(dv.Elem().Type()) {
			dv.Elem().Set(sv.Convert(dv.Elem().Type()))
		} else {
			return fmt.Errorf("fake scan dest[%d]: cannot assign %T to %s", i, src[i], dv.Elem().Type())
		}
	}
	return nil
}

type fakeCatalogEntry struct {
	ContentType   string
	Source        string
	ID            string
	Title         string
	OriginalTitle string
	Year          int32
	Adult         bool
	Alts          []AltIdentifier
	UpdatedAt     time.Time
}

type fakeTorrentEntry struct {
	InfoHash             []byte
	InfoHashV2           []byte
	Name                 string
	Size                 int64
	Private              bool
	CreatedAt            int64
	ContentType          string
	ContentSource        string
	ContentID            string
	VideoResolution      string
	VideoSource          string
	VideoCodec           string
	Video3D              string
	IsAnime              bool
	PublishedAt          int64
	Seeders              int32
	Leechers             int32
	ReleaseYear          int32
	EpisodesJSON         string
	ReleaseGroup         string
	SeedersAuthoritative bool
	TrackerCheckedAt     int64
	BaseOK               bool
	PubOK                bool
	PayloadExp           int64
}

type fakeOutboxEntry struct {
	Seq      int64
	Op       string
	InfoHash []byte
}

type fakeSyncDB struct {
	mu                sync.Mutex
	lsnCounter        uint64
	registrySig       string
	catalog           []fakeCatalogEntry
	torrents          []fakeTorrentEntry
	outbox            []fakeOutboxEntry
	kv                map[string]string
	revokeCheckErr    error
	countsQueries     int
	checkpointExecErr error
}

func newFakeSyncDB() *fakeSyncDB {
	return &fakeSyncDB{
		lsnCounter:  10,
		registrySig: "1:shadow:active:digest-v1",
		kv:          make(map[string]string),
	}
}

func (db *fakeSyncDB) nextLSNTextLocked() string {
	db.lsnCounter++
	return fmt.Sprintf("0/%X", db.lsnCounter)
}

func (db *fakeSyncDB) BeginTx(_ context.Context, _ pgx.TxOptions) (pgx.Tx, error) {
	return &fakeSyncTx{db: db}, nil
}

func (db *fakeSyncDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	switch {
	case strings.Contains(sql, "SELECT seq FROM dhtms_outbox"):
		rows := make([][]any, 0, len(db.outbox))
		for _, o := range db.outbox {
			rows = append(rows, []any{o.Seq})
		}
		return &fakeRows{rows: rows}, nil

	case strings.Contains(sql, "FROM content_attributes") && strings.Contains(sql, "WHERE key = 'id'"):
		var rows [][]any
		for _, c := range db.catalog {
			for _, a := range c.Alts {
				rows = append(rows, []any{c.ContentType, c.Source, c.ID, a.Source, a.ID})
			}
		}
		return &fakeRows{rows: rows}, nil

	case strings.Contains(sql, "FROM content\nORDER BY type, source, id"):
		rows := make([][]any, 0, len(db.catalog))
		for _, c := range db.catalog {
			rows = append(rows, []any{c.ContentType, c.Source, c.ID, c.Title, c.OriginalTitle, c.Year, c.Adult})
		}
		return &fakeRows{rows: rows}, nil

	case strings.Contains(sql, "WITH changed AS") && strings.Contains(sql, "JOIN content c"):
		since := args[0].(time.Time)
		var rows [][]any
		for _, c := range db.catalog {
			if !since.IsZero() && c.UpdatedAt.Before(since) {
				continue
			}
			altsJSON, _ := json.Marshal(c.Alts)
			if len(c.Alts) == 0 {
				altsJSON = []byte("[]")
			}
			rows = append(rows, []any{c.ContentType, c.Source, c.ID, c.Title, c.OriginalTitle, c.Year, c.Adult, string(altsJSON)})
		}
		return &fakeRows{rows: rows}, nil

	case strings.Contains(sql, "SELECT seq, info_hash FROM dhtms_outbox"):
		var rows [][]any
		for _, o := range db.outbox {
			if slices.Contains([]string{"delete", "policy", "meta"}, o.Op) && !slices.Contains(args[0].([]int64), o.Seq) {
				rows = append(rows, []any{o.Seq, o.InfoHash})
			}
		}
		return &fakeRows{rows: rows}, db.revokeCheckErr

	case strings.Contains(sql, "k.info_hash IS NOT NULL"):
		db.countsQueries++
		var rows [][]any
		for _, t := range db.torrents {
			if slices.ContainsFunc(args[0].([][]byte), func(h []byte) bool { return bytes.Equal(h, t.InfoHash) }) {
				rows = append(rows, []any{t.InfoHash, t.Seeders, t.Leechers, t.SeedersAuthoritative, t.TrackerCheckedAt})
			}
		}
		return &fakeRows{rows: rows}, nil

	case strings.Contains(sql, "SELECT seq,op,info_hash FROM dhtms_outbox"):
		var maxSeq int64
		hasCap := len(args) >= 2
		if hasCap {
			maxSeq = args[1].(int64)
		}
		var rows [][]any
		for _, o := range db.outbox {
			if hasCap && o.Seq > maxSeq {
				continue
			}
			if len(rows) < args[0].(int) {
				rows = append(rows, []any{o.Seq, o.Op, o.InfoHash})
			}
		}
		return &fakeRows{rows: rows}, nil

	case strings.Contains(sql, "torrents.info_hash"):
		var hashFilter map[string]struct{}
		if strings.Contains(sql, "torrents.info_hash = ANY(") && len(args) > 0 {
			if hs, ok := args[len(args)-1].([][]byte); ok {
				hashFilter = make(map[string]struct{}, len(hs))
				for _, h := range hs {
					hashFilter[hex.EncodeToString(h)] = struct{}{}
				}
			}
		}
		var rows [][]any
		for _, t := range db.torrents {
			if hashFilter != nil {
				_, ok1 := hashFilter[hex.EncodeToString(t.InfoHash)]
				_, ok2 := hashFilter[hex.EncodeToString(t.InfoHashV2)]
				if !ok1 && !ok2 {
					continue
				}
			}
			rows = append(rows, []any{
				t.InfoHash,
				t.InfoHashV2,
				t.Name,
				t.Size,
				t.Private,
				t.CreatedAt,
				t.ContentType,
				t.ContentSource,
				t.ContentID,
				t.VideoResolution,
				t.VideoSource,
				t.VideoCodec,
				t.Video3D,
				t.IsAnime,
				t.PublishedAt,
				t.Seeders,
				t.Leechers,
				t.ReleaseYear,
				t.EpisodesJSON,
				t.ReleaseGroup,
				t.SeedersAuthoritative,
				t.TrackerCheckedAt,
				([]*string)(nil),
				([]*int64)(nil),
				([]*string)(nil),
				t.BaseOK,
				t.PubOK,
				t.PayloadExp,
			})
		}
		return &fakeRows{rows: rows}, nil
	}
	return nil, fmt.Errorf("fakeSyncDB.Query unexpected SQL: %s", sql)
}

func (db *fakeSyncDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	db.mu.Lock()
	defer db.mu.Unlock()

	switch {
	case strings.Contains(sql, "pg_current_wal_lsn()::text, clock_timestamp()"):
		return fakeRow{vals: []any{db.nextLSNTextLocked(), time.Now().UTC()}}

	case strings.Contains(sql, "SELECT pg_current_wal_lsn()::text"):
		return fakeRow{vals: []any{db.nextLSNTextLocked()}}

	case strings.Contains(sql, "SELECT clock_timestamp()"):
		return fakeRow{vals: []any{time.Now().UTC()}}

	case strings.Contains(sql, "FROM processor_registry"):
		return fakeRow{vals: []any{db.registrySig}}

	case strings.Contains(sql, "FROM torrent_files LIMIT 1"):
		return fakeRow{vals: []any{false, int64(len(db.torrents))}}

	case strings.Contains(sql, "FROM processor_publication_reviews"):
		return fakeRow{vals: []any{int64(len(db.torrents))}}

	case strings.Contains(sql, "FROM processor_payload_reviews"):
		return fakeRow{vals: []any{int64(len(db.torrents))}}

	case strings.Contains(sql, "SELECT COALESCE(max(seq),0) FROM dhtms_outbox"):
		var maxSeq int64
		for _, o := range db.outbox {
			if o.Seq > maxSeq {
				maxSeq = o.Seq
			}
		}
		return fakeRow{vals: []any{maxSeq}}

	case strings.Contains(sql, "FROM key_values WHERE key = $1"):
		if len(args) == 1 {
			if k, ok := args[0].(string); ok {
				if v, exists := db.kv[k]; exists {
					return fakeRow{vals: []any{v}}
				}
			}
		}
		return fakeRow{err: pgx.ErrNoRows}

	case strings.Contains(sql, "WHERE c.type = $1 AND c.source = $2 AND c.id = $3"):
		ct, src, id := args[0].(string), args[1].(string), args[2].(string)
		for _, c := range db.catalog {
			if c.ContentType == ct && c.Source == src && c.ID == id {
				altsJSON, _ := json.Marshal(c.Alts)
				if len(c.Alts) == 0 {
					altsJSON = []byte("[]")
				}
				return fakeRow{vals: []any{c.Title, c.OriginalTitle, c.Year, c.Adult, string(altsJSON)}}
			}
		}
		return fakeRow{err: pgx.ErrNoRows}
	}
	return fakeRow{err: fmt.Errorf("fakeSyncDB.QueryRow unexpected SQL: %s", sql)}
}

func (db *fakeSyncDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if strings.Contains(sql, "INSERT INTO key_values") && len(args) == 2 {
		if db.checkpointExecErr != nil {
			return pgconn.NewCommandTag(""), db.checkpointExecErr
		}
		if db.kv == nil {
			db.kv = make(map[string]string)
		}
		db.kv[args[0].(string)] = args[1].(string)
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	}
	if strings.Contains(sql, "DELETE FROM dhtms_outbox") && len(args) == 1 {
		del := make(map[int64]struct{})
		for _, s := range args[0].([]int64) {
			del[s] = struct{}{}
		}
		kept := db.outbox[:0]
		for _, o := range db.outbox {
			if _, ok := del[o.Seq]; !ok {
				kept = append(kept, o)
			}
		}
		db.outbox = kept
		return pgconn.NewCommandTag("DELETE"), nil
	}
	return pgconn.NewCommandTag("OK"), nil
}

type fakeSyncTx struct {
	db *fakeSyncDB
}

func (t *fakeSyncTx) Begin(ctx context.Context) (pgx.Tx, error) { return t, nil }
func (t *fakeSyncTx) Commit(ctx context.Context) error          { return nil }
func (t *fakeSyncTx) Rollback(ctx context.Context) error        { return nil }
func (t *fakeSyncTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, nil
}
func (t *fakeSyncTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return nil }
func (t *fakeSyncTx) LargeObjects() pgx.LargeObjects                         { return pgx.LargeObjects{} }
func (t *fakeSyncTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (t *fakeSyncTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return t.db.Exec(ctx, sql, args...)
}
func (t *fakeSyncTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return t.db.Query(ctx, sql, args...)
}
func (t *fakeSyncTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return t.db.QueryRow(ctx, sql, args...)
}
func (t *fakeSyncTx) Conn() *pgx.Conn { return nil }

func TestSyncerRoutineFullBuildZeroDowntimeAndLeaseRenewal(t *testing.T) {
	db := newFakeSyncDB()
	now := time.Now().UTC().Unix()
	ihBytes, err := hex.DecodeString(strings.Repeat("ab", 20))
	require.NoError(t, err)
	db.torrents = []fakeTorrentEntry{
		{
			InfoHash:    ihBytes,
			Name:        "Zero.Downtime.Movie.2025.1080p.WEB-DL-GRP",
			Size:        4_000_000_000,
			CreatedAt:   now,
			ContentType: "movie",
			PublishedAt: now,
			BaseOK:      true,
			PubOK:       true,
		},
	}

	var (
		mu              sync.Mutex
		genID           uint64
		pgLSN           uint64
		leaseDeadline   time.Time
		buildCount      atomic.Int32
		buildInFlight   atomic.Bool
		renewDuring     atomic.Int32
		slowSecondBuild atomic.Bool
		buildEnteredCh  = make(chan struct{}, 4)
		releaseBuildCh  = make(chan struct{})
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/health":
			mu.Lock()
			g, l, active := genID, pgLSN, time.Now().Before(leaseDeadline)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(HealthResponse{
				Status:       "ok",
				GenerationID: g,
				PGLSN:        l,
				LeaseActive:  active,
				BaseEligible: 1,
				PubEligible:  1,
			})
		case "/v1/generation/build":
			_, _ = io.Copy(io.Discard, r.Body)
			n := buildCount.Add(1)
			if n == 2 && slowSecondBuild.Load() {
				buildInFlight.Store(true)
				select {
				case buildEnteredCh <- struct{}{}:
				default:
				}
				<-releaseBuildCh
				buildInFlight.Store(false)
			}
			mu.Lock()
			genID++
			pgLSN += 10
			leaseDeadline = time.Now().Add(200 * time.Millisecond)
			g, l := genID, pgLSN
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(BuildGenerationResponse{
				OK:           true,
				GenerationID: g,
				NumDocs:      1,
				PGLSN:        l,
			})
		case "/v1/policy/lease":
			var req PolicyLeaseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if buildInFlight.Load() {
				renewDuring.Add(1)
			}
			mu.Lock()
			if req.PGLSN > pgLSN {
				pgLSN = req.PGLSN
			}
			ttl := time.Duration(req.TTLMS) * time.Millisecond
			if ttl <= 0 {
				ttl = 200 * time.Millisecond
			}
			leaseDeadline = time.Now().Add(ttl)
			l := pgLSN
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(PolicyLeaseResponse{
				OK:           true,
				PGLSN:        l,
				LeaseUntilMS: uint64(time.Now().Add(ttl).UnixMilli()),
			})
		case "/v1/search":
			mu.Lock()
			active := time.Now().Before(leaseDeadline)
			mu.Unlock()
			if !active {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"governance_lease_expired","code":"lease_expired"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(SearchResponse{
				Docs: []DocHit{{
					DocID:          0,
					InfoHashV1:     strings.Repeat("ab", 20),
					Name:           "Zero.Downtime.Movie.2025.1080p.WEB-DL-GRP",
					ContentType:    1,
					PublishedEpoch: uint32(now),
					CreatedEpoch:   uint32(now),
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, err := NewClient(Config{
		Mode:     ReadModeServe,
		Endpoint: srv.URL,
		Timeout:  2 * time.Second,
	})
	require.NoError(t, err)
	defer cli.Close()

	policy, err := serving.NewPolicy(serving.Config{
		RequiredProcessor:               "test-reviewer",
		RequiredProcessorArtifactDigest: strings.Repeat("a", 64),
		RequireEnglishMainAudio:         true,
	}, []string{"xxx"}, []string{"mkv"})
	require.NoError(t, err)
	metrics := NewMetrics()
	syncer := newSyncerWithDB(db, cli, policy, Config{
		Mode:            ReadModeServe,
		Endpoint:        srv.URL,
		LeaseTTL:        200 * time.Millisecond,
		RebuildDebounce: 1 * time.Millisecond,
	}, metrics, nil)

	// 1. Cold-start FullBuild MUST fence via AwaitPolicyBuild until SyncOnce catchup completes.
	_, err = syncer.FullBuild(context.Background())
	require.NoError(t, err)
	require.True(t, cli.IsAwaitingPolicyBuild(), "cold-start build under RequireEnglishMainAudio must set awaitPolicyBuild")
	_, err = cli.Search(context.Background(), SearchRequest{Query: "zero", Tier: TierPub, Limit: 5})
	require.ErrorIs(t, err, ErrLeaseExpired, "reads must stay fenced until cold-start catchup finishes")

	// First SyncOnce clears the cold-start fence; next steady-state SyncOnce observes eligibleDocs.
	require.NoError(t, syncer.SyncOnce(context.Background()))
	require.False(t, cli.IsAwaitingPolicyBuild(), "SyncOnce catchup must clear awaitPolicyBuild")
	require.NoError(t, syncer.SyncOnce(context.Background()))
	require.Equal(t, float64(1), testutil.ToFloat64(metrics.eligibleDocs.WithLabelValues("english_audio")))

	// 2. Trigger a routine rebuild (same policy/registry signature, already bootstrapped).
	// Hold BuildGeneration open for 350ms (> 200ms LeaseTTL) and prove:
	// (a) AwaitPolicyBuild is NOT set,
	// (b) eligibleDocs is NOT zeroed,
	// (c) PolicyLease is renewed repeatedly while BuildGeneration is in flight,
	// (d) Live Search succeeds throughout the entire rebuild with ZERO downtime!
	slowSecondBuild.Store(true)
	syncer.mu.Lock()
	syncer.pendingRebuild = true
	syncer.firstNewHashAt = time.Now().Add(-time.Second)
	syncer.mu.Unlock()

	syncDone := make(chan error, 1)
	go func() {
		syncDone <- syncer.SyncOnce(context.Background())
	}()

	<-buildEnteredCh
	require.False(t, cli.IsAwaitingPolicyBuild(), "routine FullBuild must NOT call AwaitPolicyBuild")
	require.Equal(t, float64(1), testutil.ToFloat64(metrics.eligibleDocs.WithLabelValues("english_audio")),
		"routine FullBuild must NOT reset eligibleDocs")

	// Poll past LeaseTTL (200ms) while build is still blocked to verify keepalive renewals
	// keep live serving active without expiring.
	deadline := time.Now().Add(360 * time.Millisecond)
	for time.Now().Before(deadline) {
		require.False(t, cli.IsAwaitingPolicyBuild(), "awaitPolicyBuild must remain false throughout routine build")
		sr, serr := cli.Search(context.Background(), SearchRequest{Query: "zero", Tier: TierPub, Limit: 5})
		require.NoError(t, serr, "live search must succeed with zero downtime during routine FullBuild")
		require.Len(t, sr.Docs, 1)
		time.Sleep(40 * time.Millisecond)
	}
	require.GreaterOrEqual(t, renewDuring.Load(), int32(2),
		"routine FullBuild must renew active generation's PolicyLease mid-build")

	close(releaseBuildCh)
	require.NoError(t, <-syncDone)
	require.Equal(t, int32(2), buildCount.Load())

	// 3. Genuine processor_registry signature transition MUST call AwaitPolicyBuild.
	db.mu.Lock()
	db.registrySig = "2:shadow:active:digest-v2"
	db.mu.Unlock()
	require.NoError(t, syncer.SyncOnce(context.Background()))
	require.Equal(t, int32(3), buildCount.Load())
	require.True(t, cli.IsAwaitingPolicyBuild(),
		"genuine processor_registry change must fence reads via AwaitPolicyBuild")
}

func TestSyncerRoutineFullBuildAppliesMidBuildRevocationsToTheServingGeneration(t *testing.T) {
	db := newFakeSyncDB()
	now := time.Now().UTC().Unix()
	ihHex := strings.Repeat("cd", 20)
	ihBytes, err := hex.DecodeString(ihHex)
	require.NoError(t, err)
	db.torrents = []fakeTorrentEntry{
		{
			InfoHash:    ihBytes,
			Name:        "Revoked.MidBuild.Movie.2025.1080p.WEB-DL-GRP",
			Size:        4_000_000_000,
			CreatedAt:   now,
			ContentType: "movie",
			PublishedAt: now,
			Seeders:     12,
			BaseOK:      true,
			PubOK:       true,
		},
	}

	var (
		mu              sync.Mutex
		genID           uint64
		pgLSN, fence    uint64
		leaseDeadline   time.Time
		buildCount      atomic.Int32
		buildInFlight   atomic.Bool
		failPolicy      atomic.Bool
		failHealth      atomic.Bool
		swarmSeeders    atomic.Uint32
		leaseEvents     []string // "gen:op" in the order the daemon saw them
		slowSecondBuild atomic.Bool
		buildEnteredCh  = make(chan struct{}, 4)
		releaseBuildCh  = make(chan struct{})
	)

	hidden, hiddenHex := bytes.Repeat([]byte{0xef}, 20), strings.Repeat("ef", 20) // only generation 3 has it
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/health":
			if failHealth.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			mu.Lock()
			g, l, active := genID, pgLSN, time.Now().Before(leaseDeadline)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(HealthResponse{
				Status:       "ok",
				GenerationID: g,
				PGLSN:        l,
				LeaseActive:  active,
				BaseEligible: 1,
				PubEligible:  1,
			})
		case "/v1/generation/build":
			_, _ = io.Copy(io.Discard, r.Body)
			n := buildCount.Add(1)
			if n == 3 {
				db.mu.Lock()
				for i := range outboxBatchLimit {
					db.outbox = append(db.outbox, fakeOutboxEntry{Seq: int64(1000 + i), Op: "swarm", InfoHash: ihBytes})
				}
				db.outbox = append(db.outbox, fakeOutboxEntry{Seq: 9000, Op: "policy", InfoHash: hidden})
				db.mu.Unlock()
			}
			if n == 2 && slowSecondBuild.Load() {
				buildInFlight.Store(true)
				select {
				case buildEnteredCh <- struct{}{}:
				default:
				}
				<-releaseBuildCh
				buildInFlight.Store(false)
			}
			mu.Lock()
			genID++
			pgLSN += 10
			leaseDeadline = time.Now().Add(200 * time.Millisecond)
			g, l := genID, pgLSN
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(BuildGenerationResponse{
				OK:           true,
				GenerationID: g,
				NumDocs:      1,
				PGLSN:        l,
			})
		case "/v1/policy/lease":
			var req PolicyLeaseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if req.TTLMS != 0 && req.PGLSN < fence {
				mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.PGLSN > pgLSN {
				pgLSN = req.PGLSN
			}
			if req.TTLMS == 0 {
				fence = pgLSN + 1 // an expired lease reopens only at a later LSN
				leaseDeadline = time.Time{}
				leaseEvents = append(leaseEvents, fmt.Sprintf("%d:expire", genID))
			} else {
				leaseDeadline = time.Now().Add(time.Duration(req.TTLMS) * time.Millisecond)
				leaseEvents = append(leaseEvents, fmt.Sprintf("%d:renew", genID))
			}
			l := pgLSN
			until := uint64(0)
			if !leaseDeadline.IsZero() {
				until = uint64(leaseDeadline.UnixMilli())
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(PolicyLeaseResponse{
				OK:           true,
				PGLSN:        l,
				LeaseUntilMS: until,
			})
		case "/v1/sync/resolve":
			var req SyncResolveRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			docs := make(map[string]*uint32, len(req.InfoHashes))
			mu.Lock()
			third := genID == 3
			mu.Unlock()
			for _, h := range req.InfoHashes {
				if h == ihHex || h == hiddenHex && third {
					id := uint32(0)
					docs[h] = &id
				} else {
					docs[h] = nil
				}
			}
			_ = json.NewEncoder(w).Encode(SyncResolveResponse{Docs: docs})
		case "/v1/swarm/update":
			var req SwarmUpdateRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			swarmSeeders.Store(*req.Updates[0].Seeders)
			_ = json.NewEncoder(w).Encode(SwarmUpdateResponse{OK: true})
		case "/v1/policy/batch":
			var req PolicyBatchRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if failPolicy.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			mu.Lock()
			for _, op := range req.Ops {
				leaseEvents = append(leaseEvents, fmt.Sprintf("%d:%s", genID, op.Op))
			}
			l := pgLSN
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(PolicyBatchResponse{OK: true, PGLSN: l})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, err := NewClient(Config{
		Mode:     ReadModeServe,
		Endpoint: srv.URL,
		Timeout:  2 * time.Second,
	})
	require.NoError(t, err)
	defer cli.Close()

	syncer := newSyncerWithDB(db, cli, nil, Config{
		Mode:            ReadModeServe,
		Endpoint:        srv.URL,
		LeaseTTL:        150 * time.Millisecond,
		RebuildDebounce: 1 * time.Millisecond,
	}, NewMetrics(), nil)

	// 1. Initial bootstrap build.
	_, err = syncer.FullBuild(context.Background())
	require.NoError(t, err)
	require.Equal(t, int32(1), buildCount.Load())

	// 2. A revocation lands while a slow routine build is running. The serving
	// generation must hide the torrent before its lease is renewed again, a
	// failure to do so must close reads, and the new generation (built from the
	// older snapshot) must stay closed until it has the revocation too.
	since := func(n int) []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(leaseEvents[n:])
	}
	slowSecondBuild.Store(true)
	failPolicy.Store(true)
	syncer.mu.Lock()
	syncer.pendingRebuild = true
	syncer.firstNewHashAt = time.Now().Add(-time.Second)
	syncer.mu.Unlock()
	syncDone := make(chan error, 1)
	go func() {
		syncDone <- syncer.SyncOnce(context.Background())
	}()
	<-buildEnteredCh

	db.mu.Lock()
	db.torrents[0].BaseOK = false
	db.outbox = append(db.outbox, fakeOutboxEntry{Seq: 99, Op: "policy", InfoHash: ihBytes})
	db.mu.Unlock()
	mark := len(since(0))
	require.Eventually(t, func() bool { return slices.Contains(since(mark), "1:expire") }, 2*time.Second, 5*time.Millisecond,
		"an unapplied revocation must close reads")
	mark += slices.Index(since(mark), "1:expire")
	time.Sleep(150 * time.Millisecond)
	require.NotContains(t, since(mark), "1:renew", "reads must stay closed while the revocation cannot be applied")

	failPolicy.Store(false)
	mark = len(since(0))
	require.Eventually(t, func() bool { return slices.Contains(since(mark), "1:renew") }, 2*time.Second, 5*time.Millisecond,
		"reads must reopen during the build once the revocation is applied")
	events := since(mark)
	require.Less(t, slices.Index(events, "1:revoke"), slices.Index(events, "1:renew"))
	require.GreaterOrEqual(t, slices.Index(events, "1:revoke"), 0)
	require.Equal(t, int32(1), buildCount.Load()-1, "the build is still running")
	failHealth.Store(true)
	mark = len(since(0))
	require.Eventually(t, func() bool { return slices.Contains(since(mark), "1:expire") }, 2*time.Second, 5*time.Millisecond)
	failHealth.Store(false)
	mark = len(since(0))
	require.Eventually(t, func() bool { return slices.Contains(since(mark), "1:renew") }, 2*time.Second, 5*time.Millisecond,
		"one failed check must not close reads for the rest of the build")
	db.mu.Lock()
	require.Len(t, db.outbox, 1, "the new generation still needs the change")
	db.mu.Unlock()

	mark = len(since(0))
	close(releaseBuildCh)
	require.NoError(t, <-syncDone)
	require.Equal(t, int32(2), buildCount.Load())
	events = slices.DeleteFunc(since(mark), func(e string) bool { return strings.HasPrefix(e, "1:") })
	require.Equal(t, []string{"2:expire", "2:revoke", "2:renew"}, events)
	db.mu.Lock()
	remainingOutbox := len(db.outbox)
	db.mu.Unlock()
	require.Zero(t, remainingOutbox, "the change is pruned once the new generation has it")

	// The serving generation does not have this torrent, so it cannot hide it,
	// and the change waits behind a full batch of others. The new generation
	// must apply it before anyone can search there.
	syncer.mu.Lock()
	syncer.pendingRebuild, syncer.firstNewHashAt = true, time.Now().Add(-time.Second)
	syncer.mu.Unlock()
	mark = len(since(0))
	require.NoError(t, syncer.SyncOnce(context.Background()))
	require.Equal(t, int32(3), buildCount.Load())
	events = slices.DeleteFunc(since(mark), func(e string) bool { return !strings.HasPrefix(e, "3:") })
	require.Equal(t, []string{"3:expire", "3:revoke", "3:renew"}, events)

	// 3. SF3: Generation mismatch triggers FullBuild even when RequiresEnglishMainAudio is false.
	mu.Lock()
	genID = 777
	mu.Unlock()
	require.NoError(t, syncer.SyncOnce(context.Background()))
	require.Equal(t, int32(4), buildCount.Load(), "generation mismatch must trigger FullBuild regardless of RequireEnglishMainAudio")

	// 4. op='catalog_delete' schedules pendingRebuild cleanly.
	syncer.cfg.RebuildDebounce = time.Hour
	db.mu.Lock()
	db.outbox = []fakeOutboxEntry{{Seq: 100, Op: "catalog_delete"}}
	db.mu.Unlock()
	require.NoError(t, syncer.SyncOnce(context.Background()))
	require.True(t, syncer.pendingRebuild, "op='catalog_delete' must schedule pendingRebuild")

	// 5. A refresh that only changed counts never loads the full export.
	db.mu.Lock()
	db.outbox = []fakeOutboxEntry{{Seq: 101, Op: "swarm", InfoHash: ihBytes}}
	db.countsQueries = 0
	db.mu.Unlock()
	require.NoError(t, syncer.SyncOnce(context.Background()))
	require.Equal(t, 1, db.countsQueries)
	require.Equal(t, uint32(12), swarmSeeders.Load())
}

// A new generation starts from a snapshot, so it must not answer before it has
// what changed since, even if the call that closes it is lost.
func TestSyncerNewGenerationAnswersOnlyOnceCurrent(t *testing.T) {
	hash := bytes.Repeat([]byte{0xab}, 20)
	policy, err := serving.NewPolicy(serving.Config{
		RequiredProcessor:               "test-reviewer",
		RequiredProcessorArtifactDigest: strings.Repeat("a", 64),
	}, []string{"xxx"}, []string{"mkv"})
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		during func(db *fakeSyncDB, build uint64)
		passes int
		want   []string
	}{
		"hidden, behind a full batch": {func(db *fakeSyncDB, _ uint64) {
			for i := range outboxBatchLimit {
				db.outbox = append(db.outbox, fakeOutboxEntry{Seq: int64(i + 1), Op: "swarm", InfoHash: hash})
			}
			db.torrents[0].BaseOK = false
			db.outbox = append(db.outbox, fakeOutboxEntry{Seq: outboxBatchLimit + 1, Op: "policy", InfoHash: hash})
		}, 1, []string{"build 1s", "revoke", "renew"}},
		"the reviewer changed twice": {func(db *fakeSyncDB, build uint64) {
			db.registrySig = fmt.Sprintf("%d:shadow:active:digest-v1", min(build+1, 3))
		}, 2, []string{"build 1s", "build 1s", "build 1s", "renew"}},
	} {
		t.Run(name, func(t *testing.T) {
			db := newFakeSyncDB()
			db.torrents = []fakeTorrentEntry{{InfoHash: hash, Name: "Synthetic Orbit", Size: 1 << 30, ContentType: "movie", BaseOK: true, PubOK: true}}
			var (
				mu       sync.Mutex
				gen, lsn uint64
				until    time.Time
				events   []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var reply any
				in := json.NewDecoder(r.Body)
				switch r.URL.Path {
				case "/v1/health":
					reply = HealthResponse{Status: "ok", GenerationID: gen, PGLSN: lsn, LeaseActive: time.Now().Before(until)}
				case "/v1/generation/build":
					var header BuildHeaderLine
					_ = in.Decode(&header)
					_, _ = io.Copy(io.Discard, r.Body)
					gen++
					db.mu.Lock()
					tc.during(db, gen)
					db.mu.Unlock()
					lsn = max(lsn, header.PGLSN)
					lease := time.Duration(max(header.LeaseTTLMS, 1000)) * time.Millisecond
					until = time.Now().Add(lease)
					events = append(events, "build "+lease.String())
					reply = BuildGenerationResponse{OK: true, GenerationID: gen, NumDocs: 1, PGLSN: lsn}
				case "/v1/policy/lease":
					var req PolicyLeaseRequest
					_ = in.Decode(&req)
					if req.TTLMS == 0 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					lsn = req.PGLSN
					events = append(events, "renew")
					reply = PolicyLeaseResponse{OK: true, PGLSN: lsn}
				case "/v1/sync/resolve":
					id := uint32(0)
					reply = SyncResolveResponse{Docs: map[string]*uint32{hex.EncodeToString(hash): &id}}
				case "/v1/swarm/update":
					reply = SwarmUpdateResponse{OK: true}
				case "/v1/policy/batch":
					var req PolicyBatchRequest
					_ = in.Decode(&req)
					for _, op := range req.Ops {
						events = append(events, op.Op)
					}
					lsn = max(lsn, req.PGLSN)
					reply = PolicyBatchResponse{OK: true, PGLSN: lsn}
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer srv.Close()
			cfg := Config{Mode: ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second}
			cli, err := NewClient(cfg)
			require.NoError(t, err)
			defer cli.Close()
			syncer := newSyncerWithDB(db, cli, policy, cfg, NewMetrics(), nil)
			for range tc.passes {
				require.NoError(t, syncer.SyncOnce(t.Context()))
			}
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, tc.want, events)
		})
	}
}

func TestSyncerIncrementalCatalogOverlayZeroFullBuild(t *testing.T) {
	db := newFakeSyncDB()
	now := time.Now().UTC()
	baseHash, err := hex.DecodeString(strings.Repeat("11", 20))
	require.NoError(t, err)
	newHash, err := hex.DecodeString(strings.Repeat("22", 20))
	require.NoError(t, err)

	db.catalog = []fakeCatalogEntry{
		{
			ContentType: "movie",
			Source:      "tmdb",
			ID:          "100",
			Title:       "Existing Movie",
			Year:        2020,
			UpdatedAt:   now.Add(-time.Hour),
		},
	}
	db.torrents = []fakeTorrentEntry{
		{
			InfoHash:      baseHash,
			Name:          "Existing.Movie.2020.1080p.BluRay",
			Size:          5_000_000_000,
			CreatedAt:     now.Add(-time.Hour).Unix(),
			ContentType:   "movie",
			ContentSource: "tmdb",
			ContentID:     "100",
			PublishedAt:   now.Add(-time.Hour).Unix(),
			ReleaseYear:   2020,
			BaseOK:        true,
			PubOK:         true,
		},
	}

	type mockEntity struct {
		eid uint32
		req CatalogUpsertRequest
	}
	var (
		mu               sync.Mutex
		buildCount       atomic.Int32
		catalogUpserts   atomic.Int32
		l0Upserts        atomic.Int32
		catalogReturn404 atomic.Bool
		nextEID          uint32 = 2
		entities                = map[uint32]mockEntity{
			1: {
				eid: 1,
				req: CatalogUpsertRequest{
					ContentType: 1, Source: "tmdb", ID: "100", Title: "Existing Movie", ReleaseYear: 2020,
				},
			},
		}
		l0Docs     []L0UpsertItem
		pgLSN      uint64 = 10
		genID      uint64
		lastL0Req  L0UpsertItem
		lastCatReq CatalogUpsertRequest
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/health":
			mu.Lock()
			g, l, l0n := genID, pgLSN, len(l0Docs)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(HealthResponse{
				Status:       "ok",
				GenerationID: g,
				PGLSN:        l,
				LeaseActive:  true,
				L0Count:      l0n,
			})
		case "/v1/generation/build":
			_, _ = io.Copy(io.Discard, r.Body)
			buildCount.Add(1)
			mu.Lock()
			genID++
			pgLSN += 10
			g, l := genID, pgLSN
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(BuildGenerationResponse{OK: true, GenerationID: g, NumDocs: 1, PGLSN: l})
		case "/v1/policy/lease":
			var req PolicyLeaseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if req.PGLSN > pgLSN {
				pgLSN = req.PGLSN
			}
			l := pgLSN
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(PolicyLeaseResponse{OK: true, PGLSN: l, LeaseUntilMS: uint64(time.Now().Add(time.Minute).UnixMilli())})
		case "/v1/sync/resolve":
			var req SyncResolveRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			docs := make(map[string]*uint32, len(req.InfoHashes))
			for _, h := range req.InfoHashes {
				if h == strings.Repeat("11", 20) {
					id := uint32(0)
					docs[h] = &id
				} else {
					docs[h] = nil
				}
			}
			_ = json.NewEncoder(w).Encode(SyncResolveResponse{Docs: docs})
		case "/v1/catalog/upsert":
			if catalogReturn404.Load() {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"not_found"}`))
				return
			}
			var req CatalogUpsertRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			catalogUpserts.Add(1)
			mu.Lock()
			eid := nextEID
			nextEID++
			entities[eid] = mockEntity{eid: eid, req: req}
			lastCatReq = req
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(CatalogUpsertResponse{OK: true, EntityID: eid})
		case "/v1/l0/upsert":
			var req L0UpsertRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			l0Upserts.Add(1)
			mu.Lock()
			docIDs := make([]uint32, 0, len(req.Docs))
			for _, d := range req.Docs {
				docIDs = append(docIDs, uint32(100+len(l0Docs)))
				l0Docs = append(l0Docs, d)
				lastL0Req = d
			}
			l0Count := len(l0Docs)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(L0UpsertResponse{OK: true, Upserted: len(req.Docs), L0Count: l0Count, DocIDs: docIDs})
		case "/v1/swarm/update":
			var req SwarmUpdateRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(SwarmUpdateResponse{OK: true, Seq: 1, Applied: len(req.Updates)})
		case "/v1/policy/batch":
			_ = json.NewEncoder(w).Encode(PolicyBatchResponse{OK: true, PGLSN: pgLSN})
		case "/v1/lookup":
			var req LookupRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			mu.Lock()
			var matchedEID uint32
			var matchedEnt mockEntity
			for eid, ent := range entities {
				if ent.req.Source == req.ContentSource && ent.req.ID == req.ContentID {
					matchedEID = eid
					matchedEnt = ent
					break
				}
				for _, alt := range ent.req.AltIdentifiers {
					if alt.Source == req.ContentSource && alt.ID == req.ContentID {
						matchedEID = eid
						matchedEnt = ent
						break
					}
				}
				if matchedEID != 0 {
					break
				}
			}
			var linked []DocHit
			if matchedEID != 0 {
				for idx, d := range l0Docs {
					if d.EntityID == matchedEID {
						zero := uint32(0)
						two := uint32(2)
						linked = append(linked, DocHit{
							DocID:                uint32(100 + idx),
							InfoHashV1:           d.InfoHashV1,
							Name:                 d.Name,
							SizeBytes:            d.SizeBytes,
							ContentType:          d.ContentType,
							EntityID:             d.EntityID,
							ContentSource:        matchedEnt.req.Source,
							ContentID:            matchedEnt.req.ID,
							ContentTitle:         matchedEnt.req.Title,
							AltIdentifiers:       matchedEnt.req.AltIdentifiers,
							Year:                 matchedEnt.req.ReleaseYear,
							PublishedEpoch:       d.PublishedEpoch,
							CreatedEpoch:         d.CreatedEpoch,
							EpisodesJson:         d.EpisodesJson,
							ReleaseGroup:         d.ReleaseGroup,
							Seeders:              &zero,
							Leechers:             &two,
							SeedersAuthoritative: d.SeedersAuthoritative,
							TrackerCheckedAt:     d.TrackerCheckedAt,
						})
					}
				}
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(LookupResponse{
				EntityFound: matchedEID != 0,
				Linked:      linked,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, err := NewClient(Config{Mode: ReadModeServe, Endpoint: srv.URL, Timeout: 2 * time.Second})
	require.NoError(t, err)
	defer cli.Close()

	syncer := newSyncerWithDB(db, cli, nil, Config{
		Mode:            ReadModeServe,
		Endpoint:        srv.URL,
		LeaseTTL:        30 * time.Second,
		RebuildDebounce: 1 * time.Millisecond,
	}, NewMetrics(), nil)

	// Initial FullBuild (count == 1).
	_, err = syncer.FullBuild(context.Background())
	require.NoError(t, err)
	require.Equal(t, int32(1), buildCount.Load())

	// Add a brand-new TV show content row (TMDB + TVDB + IMDB) AND a brand-new torrent referencing it,
	// with op='catalog' + op='upsert' in dhtms_outbox.
	db.mu.Lock()
	db.catalog = append(db.catalog, fakeCatalogEntry{
		ContentType: "tv_show",
		Source:      "tmdb",
		ID:          "95479",
		Title:       "Severance",
		Year:        2022,
		Alts: []AltIdentifier{
			{Source: "tvdb", ID: "371980"},
			{Source: "imdb", ID: "tt11280740"},
		},
		UpdatedAt: time.Now().UTC(),
	})
	db.torrents = append(db.torrents, fakeTorrentEntry{
		InfoHash:             newHash,
		Name:                 "Severance.S02E04.1080p.WEB-DL.H265-FLUX",
		Size:                 2_400_000_000,
		CreatedAt:            now.Unix(),
		ContentType:          "tv_show",
		ContentSource:        "tmdb",
		ContentID:            "95479",
		VideoResolution:      "1080p",
		PublishedAt:          now.Unix(),
		Seeders:              0,
		Leechers:             2,
		ReleaseYear:          2022,
		EpisodesJSON:         `{"2":{"4":{}}}`,
		ReleaseGroup:         "FLUX",
		SeedersAuthoritative: false,
		TrackerCheckedAt:     0,
		BaseOK:               true,
		PubOK:                true,
	})
	db.outbox = []fakeOutboxEntry{
		{Seq: 1, Op: "catalog"},
		{Seq: 2, Op: "upsert", InfoHash: newHash},
	}
	db.mu.Unlock()

	require.NoError(t, syncer.SyncOnce(context.Background()))

	// ZERO additional FullBuild must occur!
	require.Equal(t, int32(1), buildCount.Load(), "op='catalog' + new L0 entity must NOT trigger FullBuild")
	require.False(t, syncer.pendingRebuild, "pendingRebuild must remain false after incremental catalog upsert")
	require.Equal(t, int32(1), catalogUpserts.Load())
	require.Equal(t, int32(1), l0Upserts.Load())

	mu.Lock()
	gotCat := lastCatReq
	gotL0 := lastL0Req
	mu.Unlock()
	require.Equal(t, "tmdb", gotCat.Source)
	require.Equal(t, "95479", gotCat.ID)
	require.Equal(t, uint16(2022), gotCat.ReleaseYear)
	require.Equal(t, []AltIdentifier{{Source: "tvdb", ID: "371980"}, {Source: "imdb", ID: "tt11280740"}}, gotCat.AltIdentifiers)
	require.Equal(t, uint32(2), gotL0.EntityID)
	require.Equal(t, `{"2":{"4":{}}}`, gotL0.EpisodesJson)
	require.Equal(t, "FLUX", gotL0.ReleaseGroup)
	require.False(t, gotL0.SeedersAuthoritative)
	require.Equal(t, uint32(0), gotL0.TrackerCheckedAt)

	// Immediately searchable by TMDB, TVDB, and IMDB!
	for _, probe := range []struct {
		src string
		id  string
	}{
		{"tmdb", "95479"},
		{"tvdb", "371980"},
		{"imdb", "tt11280740"},
	} {
		lu, err := cli.Lookup(context.Background(), LookupRequest{
			ContentType:   ContentTypeToCode("tv_show"),
			ContentSource: probe.src,
			ContentID:     probe.id,
			Tier:          TierBase,
			Limit:         10,
		})
		require.NoError(t, err)
		require.True(t, lu.EntityFound, "expected lookup hit for %s=%s", probe.src, probe.id)
		require.Len(t, lu.Linked, 1)
		require.Equal(t, strings.Repeat("22", 20), lu.Linked[0].InfoHashV1)
	}

	// Backward compatibility: if older dh-tmsd returns 404 for /v1/catalog/upsert, fall back to pendingRebuild.
	catalogReturn404.Store(true)
	db.mu.Lock()
	db.outbox = []fakeOutboxEntry{{Seq: 3, Op: "catalog"}}
	db.mu.Unlock()
	syncer.cfg.RebuildDebounce = time.Hour // keep pendingRebuild observable before debounce elapses
	require.NoError(t, syncer.SyncOnce(context.Background()))
	require.True(t, syncer.pendingRebuild, "404 from /v1/catalog/upsert must fall back to pendingRebuild")
}

func TestBuildTorrentExportSQLAndDocHitHydration(t *testing.T) {
	syncer := newSyncerWithDB(nil, nil, nil, Config{}, NewMetrics(), nil)
	sqlText, _ := syncer.buildTorrentExportSQL(false, false)
	require.Contains(t, sqlText, "COALESCE(tc.episodes::text, '') AS episodes_json")
	require.Contains(t, sqlText, "COALESCE(tc.release_group, '') AS release_group")
	require.Contains(t, sqlText, "tts_tracker.source = 'tracker'")
	require.Contains(t, sqlText, "(tts_tracker.info_hash IS NOT NULL) AS seeders_authoritative")
	require.Contains(t, sqlText, "tracker_checked_at")

	gated, err := serving.NewPolicy(serving.Config{
		RequiredProcessor: "reviewer", RequiredProcessorArtifactDigest: strings.Repeat("a", 64),
	}, []string{"siterip"}, []string{"mkv"})
	require.NoError(t, err)
	gatedSQL, _ := newSyncerWithDB(nil, nil, gated, Config{}, NewMetrics(), nil).buildTorrentExportSQL(false, false)
	require.Contains(t, gatedSQL, "ORDER BY torrents.info_hash) gate", "a gated build must read the joined tables in storage order")

	zero := uint32(0)
	leechers := uint32(3)
	pubEpoch := uint32(1_760_000_000)
	checkedEpoch := uint32(1_760_010_000)

	// 1. Non-authoritative zero-seeder hit MUST attach source="dht", NOT "tracker".
	dhtHit := DocHit{
		InfoHashV1:           strings.Repeat("cc", 20),
		Name:                 "Severance.S02E04.1080p.WEB-DL-FLUX",
		SizeBytes:            2_500_000_000,
		ContentType:          ContentTypeToCode(string(model.ContentTypeTvShow)),
		Resolution:           ResolutionToCode("1080p"),
		ContentSource:        "tmdb",
		ContentID:            "95479",
		ContentTitle:         "Severance",
		AltIdentifiers:       []AltIdentifier{{Source: "tvdb", ID: "371980"}, {Source: "imdb", ID: "tt11280740"}},
		Year:                 2022,
		PublishedEpoch:       pubEpoch,
		CreatedEpoch:         pubEpoch,
		EpisodesJson:         `{"2":{"4":{}}}`,
		ReleaseGroup:         "FLUX",
		Seeders:              &zero,
		Leechers:             &leechers,
		SeedersAuthoritative: false,
		TrackerCheckedAt:     0,
	}
	tcDHT, ok := DocHitToTorrentContent(dhtHit, "", "")
	require.True(t, ok)
	require.Equal(t, model.ContentTypeTvShow, tcDHT.Content.Type)
	require.Equal(t, "tmdb", tcDHT.Content.Source)
	require.Equal(t, "95479", tcDHT.Content.ID)
	require.Equal(t, "Severance", tcDHT.Content.Title)
	require.Equal(t, model.Year(2022), tcDHT.Content.ReleaseYear)
	require.Equal(t, model.Episodes{2: {4: {}}}, tcDHT.Episodes)
	require.True(t, tcDHT.ReleaseGroup.Valid)
	require.Equal(t, "FLUX", tcDHT.ReleaseGroup.String)
	tvdbVal, hasTVDB := tcDHT.Content.Identifier("tvdb")
	require.True(t, hasTVDB)
	require.Equal(t, "371980", tvdbVal)
	imdbVal, hasIMDB := tcDHT.Content.Identifier("imdb")
	require.True(t, hasIMDB)
	require.Equal(t, "tt11280740", imdbVal)
	require.Len(t, tcDHT.Torrent.Sources, 1)
	require.Equal(t, "dht", tcDHT.Torrent.Sources[0].Source)

	// 2. Authoritative tracker hit MUST attach SourceKeyTracker with exact tracker_checked_at.
	trkHit := dhtHit
	trkHit.SeedersAuthoritative = true
	trkHit.TrackerCheckedAt = checkedEpoch
	tcTrk, ok := DocHitToTorrentContent(trkHit, "", "")
	require.True(t, ok)
	require.Len(t, tcTrk.Torrent.Sources, 1)
	require.Equal(t, model.SourceKeyTracker, tcTrk.Torrent.Sources[0].Source)
	require.Equal(t, time.Unix(int64(checkedEpoch), 0).UTC(), tcTrk.Torrent.Sources[0].UpdatedAt)
}

func TestSyncerRealDaemonCatalogOverlayAndHydration(t *testing.T) {
	bin := strings.TrimSpace(os.Getenv("DH_TMSD_BIN"))
	if bin == "" {
		t.Skip("DH_TMSD_BIN not set; skipping real dh-tmsd syncer wire test")
	}

	tmpDir := t.TempDir()
	dbRoot := filepath.Join(tmpDir, "db")
	walDir := filepath.Join(tmpDir, "wal")
	sockPath := filepath.Join(tmpDir, "dh-tmsd.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const authTok = "syncer-wire-test-token"
	srvCmd := exec.CommandContext(
		ctx,
		bin,
		"serve",
		"--db-root", dbRoot,
		"--wal-dir", walDir,
		"--listen", "unix://"+sockPath,
		"--pg-lsn", "1",
		"--initial-lease-ms", "60000",
	)
	srvCmd.Env = append(os.Environ(), "DH_TMS_AUTH_TOKEN="+authTok)
	require.NoError(t, srvCmd.Start())
	t.Cleanup(func() {
		cancel()
		_ = srvCmd.Wait()
	})

	cli, err := NewClient(Config{
		Mode:      ReadModeServe,
		Endpoint:  "unix://" + sockPath,
		AuthToken: authTok,
		Timeout:   3 * time.Second,
	})
	require.NoError(t, err)
	defer cli.Close()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, herr := cli.Health(ctx); herr == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	db := newFakeSyncDB()
	now := time.Now().UTC().Truncate(time.Second)
	baseHash, _ := hex.DecodeString(strings.Repeat("a1", 20))
	newHash, _ := hex.DecodeString(strings.Repeat("b2", 20))
	checkedAt := now.Add(-5 * time.Minute).Unix()

	db.catalog = []fakeCatalogEntry{{
		ContentType: "movie",
		Source:      "tmdb",
		ID:          "629",
		Title:       "The Usual Suspects",
		Year:        1995,
		Alts:        []AltIdentifier{{Source: "imdb", ID: "tt0114814"}},
		UpdatedAt:   now.Add(-time.Hour),
	}}
	db.torrents = []fakeTorrentEntry{{
		InfoHash:             baseHash,
		Name:                 "The.Usual.Suspects.1995.1080p.BluRay-SPARKS",
		Size:                 8_000_000_000,
		CreatedAt:            now.Add(-time.Hour).Unix(),
		ContentType:          "movie",
		ContentSource:        "tmdb",
		ContentID:            "629",
		VideoResolution:      "1080p",
		PublishedAt:          now.Add(-time.Hour).Unix(),
		Seeders:              14,
		Leechers:             2,
		ReleaseYear:          1995,
		ReleaseGroup:         "SPARKS",
		SeedersAuthoritative: true,
		TrackerCheckedAt:     checkedAt,
		BaseOK:               true,
		PubOK:                true,
	}}

	syncer := newSyncerWithDB(db, cli, nil, Config{
		Mode:            ReadModeServe,
		Endpoint:        "unix://" + sockPath,
		AuthToken:       authTok,
		LeaseTTL:        30 * time.Second,
		RebuildDebounce: 1 * time.Millisecond,
	}, NewMetrics(), nil)

	// 1. Initial FullBuild on real dh-tmsd hydrates catalog IDs, release_group, and tracker auth!
	buildResp, err := syncer.FullBuild(ctx)
	require.NoError(t, err)
	gen1 := buildResp.GenerationID
	require.GreaterOrEqual(t, gen1, uint64(1))
	require.NoError(t, syncer.SyncOnce(ctx))

	lu1, err := cli.Lookup(ctx, LookupRequest{
		ContentType:   ContentTypeToCode("movie"),
		ContentSource: "imdb",
		ContentID:     "tt0114814",
		Tier:          TierBase,
		Limit:         10,
	})
	require.NoError(t, err)
	require.True(t, lu1.EntityFound)
	require.Len(t, lu1.Linked, 1)
	require.Equal(t, "tmdb", lu1.Linked[0].ContentSource)
	require.Equal(t, "629", lu1.Linked[0].ContentID)
	require.Equal(t, "SPARKS", lu1.Linked[0].ReleaseGroup)
	require.True(t, lu1.Linked[0].SeedersAuthoritative)
	require.Equal(t, uint32(checkedAt), lu1.Linked[0].TrackerCheckedAt)

	// 2. Add new TV content + torrent via outbox op='catalog' + op='upsert'; SyncOnce uses L0 overlay with ZERO FullBuild!
	db.mu.Lock()
	db.catalog = append(db.catalog, fakeCatalogEntry{
		ContentType: "tv_show",
		Source:      "tmdb",
		ID:          "95479",
		Title:       "Severance",
		Year:        2022,
		Alts: []AltIdentifier{
			{Source: "tvdb", ID: "371980"},
			{Source: "imdb", ID: "tt11280740"},
		},
		UpdatedAt: time.Now().UTC(),
	})
	db.torrents = append(db.torrents, fakeTorrentEntry{
		InfoHash:             newHash,
		Name:                 "Severance.S02E04.1080p.WEB-DL.H265-FLUX",
		Size:                 2_400_000_000,
		CreatedAt:            now.Unix(),
		ContentType:          "tv_show",
		ContentSource:        "tmdb",
		ContentID:            "95479",
		VideoResolution:      "1080p",
		PublishedAt:          now.Unix(),
		Seeders:              0,
		Leechers:             3,
		ReleaseYear:          2022,
		EpisodesJSON:         `{"2":{"4":{}}}`,
		ReleaseGroup:         "FLUX",
		SeedersAuthoritative: false,
		TrackerCheckedAt:     0,
		BaseOK:               true,
		PubOK:                true,
	})
	db.outbox = []fakeOutboxEntry{
		{Seq: 1, Op: "catalog"},
		{Seq: 2, Op: "upsert", InfoHash: newHash},
	}
	db.mu.Unlock()

	require.NoError(t, syncer.SyncOnce(ctx))

	h2, err := cli.Health(ctx)
	require.NoError(t, err)
	require.Equal(t, gen1, h2.GenerationID, "incremental catalog + L0 torrent must NOT trigger FullBuild")

	for _, probe := range [][2]string{{"tmdb", "95479"}, {"tvdb", "371980"}, {"imdb", "tt11280740"}} {
		lu, err := cli.Lookup(ctx, LookupRequest{
			ContentType:   ContentTypeToCode("tv_show"),
			ContentSource: probe[0],
			ContentID:     probe[1],
			Tier:          TierBase,
			Limit:         10,
		})
		require.NoError(t, err)
		require.True(t, lu.EntityFound, "expected real dh-tmsd lookup hit for %s=%s", probe[0], probe[1])
		require.Len(t, lu.Linked, 1)
		hit := lu.Linked[0]
		require.Equal(t, strings.Repeat("b2", 20), hit.InfoHashV1)
		require.Equal(t, "tmdb", hit.ContentSource)
		require.Equal(t, "95479", hit.ContentID)
		require.Equal(t, "Severance", hit.ContentTitle)
		require.Equal(t, uint16(2022), hit.Year)
		require.Equal(t, `{"2":{"4":{}}}`, hit.EpisodesJson)
		require.Equal(t, "FLUX", hit.ReleaseGroup)
		require.False(t, hit.SeedersAuthoritative)
		require.Equal(t, uint32(0), hit.TrackerCheckedAt)

		tc, ok := DocHitToTorrentContent(hit, "", "")
		require.True(t, ok)
		require.Equal(t, model.Episodes{2: {4: {}}}, tc.Episodes)
		require.Equal(t, "FLUX", tc.ReleaseGroup.String)
		require.Equal(t, "dht", tc.Torrent.Sources[0].Source)
	}
}
