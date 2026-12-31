package dhtms

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const daemonBodyCap = 16 * 1024 * 1024 // MAX_BODY_BYTES in dh-tmsd

// fileTreeDB gives fakeSyncDB's torrents file trees.
type fileTreeDB struct {
	*fakeSyncDB
	paths map[string][]string // by hex v1 hash
}

func (db *fileTreeDB) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return &fileTreeTx{fakeSyncTx: &fakeSyncTx{db: db.fakeSyncDB}, tree: db}, nil
}

func (db *fileTreeDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := db.fakeSyncDB.Query(ctx, sql, args...)
	if err != nil || !strings.Contains(sql, "AS file_paths") {
		return rows, err
	}
	for _, row := range rows.(*fakeRows).rows {
		tree := db.paths[hex.EncodeToString(row[0].([]byte))]
		paths, sizes, exts := make([]*string, len(tree)), make([]*int64, len(tree)), make([]*string, len(tree))
		size, ext := int64(1_000_000), "mkv"
		for i := range tree {
			paths[i], sizes[i], exts[i] = &tree[i], &size, &ext
		}
		row[22], row[23], row[24] = paths, sizes, exts
	}
	return rows, nil
}

type fileTreeTx struct {
	*fakeSyncTx
	tree *fileTreeDB
}

func (t *fileTreeTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return t.tree.Query(ctx, sql, args...)
}

func syntheticHash(i int) []byte {
	h := make([]byte, 20)
	binary.BigEndian.PutUint32(h[16:], uint32(i)+1)
	return h
}

func syntheticPaths(files, width int) []string {
	paths := make([]string, files)
	for i := range paths {
		prefix := fmt.Sprintf("Synthetic.Orbit/%05d.", i)
		paths[i] = prefix + strings.Repeat("a", width-len(prefix))
	}
	return paths
}

func (db *fileTreeDB) add(i int, name string, paths []string) string {
	hash := syntheticHash(i)
	key := hex.EncodeToString(hash)
	db.torrents = append(db.torrents, fakeTorrentEntry{
		InfoHash: hash, Name: name, Size: 1 << 30, CreatedAt: 1_750_000_000,
		PublishedAt: 1_750_000_000, Seeders: 7, Leechers: 1, BaseOK: true, PubOK: true,
	})
	db.paths[key] = paths
	return key
}

func (db *fileTreeDB) queue(op string, i int) {
	db.outbox = append(db.outbox, fakeOutboxEntry{Seq: int64(len(db.outbox) + 1), Op: op, InfoHash: syntheticHash(i)})
}

// cappedDaemon is a stand-in for dh-tmsd that enforces its body cap. HTTP handlers
// can overlap during health checks and generation rebuilds.
type cappedDaemon struct {
	mu      sync.Mutex
	t       *testing.T
	gen     uint64
	wal     uint64
	leases  int // renewals
	calls   []string
	bodies  []int
	ids     map[string]uint32
	docs    map[uint32]L0UpsertItem
	granted map[uint32]bool
	counted map[uint32]bool
	streams [][]byte
	fail    func(upsert int, req L0UpsertRequest) (status int, body string)
}

func newCappedDaemon(t *testing.T, db syncDB) (*cappedDaemon, *Syncer) {
	d := &cappedDaemon{
		t: t, wal: 10, ids: map[string]uint32{}, docs: map[uint32]L0UpsertItem{},
		granted: map[uint32]bool{}, counted: map[uint32]bool{},
	}
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	cfg := Config{Mode: ReadModeServe, Endpoint: srv.URL, Timeout: 30 * time.Second, LeaseTTL: time.Minute, RebuildDebounce: time.Hour}
	cli, err := NewClient(cfg)
	require.NoError(t, err)
	t.Cleanup(cli.Close)
	s := newSyncerWithDB(db, cli, nil, cfg, NewMetrics(), nil)
	_, err = s.FullBuild(context.Background())
	require.NoError(t, err)
	require.NoError(t, s.SyncOnce(context.Background()))
	d.leases, d.calls, d.bodies = 0, nil, nil
	return d, s
}

func (d *cappedDaemon) index(key string, docID uint32) {
	d.ids[key], d.granted[docID] = docID, true
}

func (d *cappedDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		d.t.Errorf("read %s: %v", r.URL.Path, err)
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	decode := func(v any) {
		if err := json.Unmarshal(raw, v); err != nil {
			d.t.Errorf("decode %s: %v", r.URL.Path, err)
		}
	}
	if r.URL.Path == "/v1/generation/build" {
		d.gen++
		d.wal++
		d.streams = append(d.streams, raw)
		reply(BuildGenerationResponse{OK: true, GenerationID: d.gen, PGLSN: d.wal})
		return
	}
	if len(raw) > daemonBodyCap {
		d.t.Errorf("%s body is %d bytes, over the daemon cap", r.URL.Path, len(raw))
		http.Error(w, `{"error":"payload_too_large","code":"payload_too_large"}`, http.StatusRequestEntityTooLarge)
		return
	}
	switch r.URL.Path {
	case "/v1/health":
		wal := d.wal
		reply(HealthResponse{Status: "ok", GenerationID: d.gen, PGLSN: d.wal, PolicyWALLSN: &wal, LeaseActive: true})
	case "/v1/policy/lease":
		var req PolicyLeaseRequest
		decode(&req)
		if req.TTLMS > 0 {
			d.leases++
		}
		reply(PolicyLeaseResponse{OK: true, PGLSN: req.PGLSN})
	case "/v1/sync/resolve":
		var req SyncResolveRequest
		decode(&req)
		out := SyncResolveResponse{Docs: map[string]*uint32{}}
		for _, h := range req.InfoHashes {
			out.Docs[h] = nil
			if id, ok := d.ids[h]; ok {
				out.Docs[h] = &id
			}
		}
		reply(out)
	case "/v1/l0/upsert":
		var req L0UpsertRequest
		decode(&req)
		d.bodies = append(d.bodies, len(raw))
		d.calls = append(d.calls, "upsert")
		if d.fail != nil {
			if status, body := d.fail(len(d.bodies), req); status != 0 {
				http.Error(w, body, status)
				return
			}
		}
		out := L0UpsertResponse{OK: true, Upserted: len(req.Docs)}
		for _, item := range req.Docs {
			id, ok := d.ids[item.InfoHashV1]
			if !ok {
				id = uint32(1000 + len(d.docs))
				d.ids[item.InfoHashV1] = id
			}
			if item.DocID != nil && *item.DocID != id {
				d.t.Errorf("edit of %s carries doc id %d, want %d", item.InfoHashV1, *item.DocID, id)
			}
			d.docs[id] = item
			out.DocIDs = append(out.DocIDs, id)
		}
		out.L0Count = len(d.docs)
		reply(out)
	case "/v1/policy/batch":
		var req PolicyBatchRequest
		decode(&req)
		d.calls = append(d.calls, "policy")
		if req.PGLSN <= d.wal {
			d.t.Errorf("policy batch LSN %d does not advance %d", req.PGLSN, d.wal)
		}
		d.wal = req.PGLSN
		for _, op := range req.Ops {
			switch op.Op {
			case "grant_base":
				d.granted[*op.DocID] = true
			case "revoke":
				d.granted[*op.DocID] = false
			}
		}
		reply(PolicyBatchResponse{OK: true, Applied: len(req.Ops), PGLSN: req.PGLSN})
	case "/v1/swarm/update":
		var req SwarmUpdateRequest
		decode(&req)
		d.calls = append(d.calls, "swarm")
		for _, u := range req.Updates {
			d.counted[*u.DocID] = true
		}
		reply(SwarmUpdateResponse{OK: true, Applied: len(req.Updates)})
	default:
		http.NotFound(w, r)
	}
}

func newFileTreeDB() *fileTreeDB {
	return &fileTreeDB{fakeSyncDB: newFakeSyncDB(), paths: map[string][]string{}}
}

func TestL0ItemSizeBoundsItsEncoding(t *testing.T) {
	// Every field at its widest, including any added later.
	fill := func(text string) L0UpsertItem {
		docID := ^uint32(0)
		item := L0UpsertItem{DocID: &docID}
		v := reflect.ValueOf(&item).Elem()
		for i := range v.NumField() {
			f := v.Field(i)
			switch f.Kind() {
			case reflect.String:
				f.SetString(text)
			case reflect.Bool:
				f.SetBool(true)
			case reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
				f.SetUint(^uint64(0) >> (64 - f.Type().Bits()))
			case reflect.Pointer, reflect.Slice:
			default:
				t.Fatalf("teach l0ItemSize and this test about L0UpsertItem.%s", v.Type().Field(i).Name)
			}
		}
		for range 50 {
			item.FilePaths = append(item.FilePaths, text)
			item.Files = append(item.Files, BuildFileInput{Path: text, Size: ^uint64(0), Extension: text})
		}
		return item
	}
	texts := []string{
		"", "plain/ascii path.mkv", `quo"te\slash`, "a<b>c&d", "tab\tnl\ncr\rbell\a\x00\x7f",
		"日本語/ファイル.mkv", "emoji 🎬", "sep\u2028\u2029", "bad\xff\xfe\xe6\x97 utf8", "\ufffd",
	}
	rng := rand.New(rand.NewSource(1))
	for range 200 {
		b := make([]byte, rng.Intn(80))
		rng.Read(b)
		texts = append(texts, string(b))
	}
	for _, text := range texts {
		encoded, err := json.Marshal(text)
		require.NoError(t, err)
		require.GreaterOrEqual(t, jsonStringSize(text), len(encoded)-2, "%q", text)

		item := fill(text)
		raw, err := json.Marshal(L0UpsertRequest{Docs: []L0UpsertItem{item}, Sync: true})
		require.NoError(t, err)
		require.GreaterOrEqual(t, l0RequestOverhead+l0ItemSize(&item), len(raw), "%q", text)
	}
	// Ordinary text must not be overestimated into needless requests.
	for _, text := range []string{"日本語/ファイル.mkv", `quo"te\slash`, "a<b>c&d", "sep\u2028"} {
		encoded, err := json.Marshal(text)
		require.NoError(t, err)
		require.Equal(t, len(encoded)-2, jsonStringSize(text), "%q", text)
	}
}

// The reported backlog: 2,000 documents of 60 files with 80-byte paths did not
// fit one request, so neither they nor the deletion queued with them applied.
func TestSyncerSplitsLargeBacklogByBytes(t *testing.T) {
	db := newFileTreeDB()
	d, s := newCappedDaemon(t, db)
	const edits, inserts, deleted = 1000, 999, 5000
	want := map[string]string{}
	for i := range edits + inserts {
		name := fmt.Sprintf("Synthetic.Orbit.S01E%04d.1080p", i)
		key := db.add(i, name, syntheticPaths(60, 200))
		want[key] = name
		if i < edits {
			d.index(key, uint32(i))
		}
		db.queue("upsert", i)
	}
	d.index(hex.EncodeToString(syntheticHash(deleted)), 999_999)
	db.queue("delete", deleted)

	require.NoError(t, s.SyncOnce(context.Background()))

	require.Greater(t, len(d.bodies), 2)
	for _, n := range d.bodies {
		require.LessOrEqual(t, n, l0BatchBytes)
	}
	require.Len(t, d.docs, len(want))
	for key, name := range want {
		id, ok := d.ids[key]
		require.True(t, ok)
		require.Equal(t, name, d.docs[id].Name, "doc id must stay paired with its document")
		require.Len(t, d.docs[id].Files, 60)
		require.Equal(t, uint32(60), d.docs[id].FilesCount)
		require.True(t, d.granted[id])
		require.True(t, d.counted[id])
	}
	require.False(t, d.granted[999_999], "the deletion must apply")
	// Inserts, then policy, then edits, then counts.
	require.Regexp(t, `^(upsert )+policy (upsert )+swarm $`, strings.Join(d.calls, " ")+" ")
	require.Empty(t, db.outbox)
	require.Equal(t, 1, d.leases)
}

func TestSyncerSendsReportedBatchWithoutDuplicatePaths(t *testing.T) {
	db := newFileTreeDB()
	d, s := newCappedDaemon(t, db)
	for i := range outboxBatchLimit {
		db.add(i, "Synthetic.Orbit", syntheticPaths(60, 80))
		db.queue("upsert", i)
	}
	require.NoError(t, s.SyncOnce(context.Background()))
	require.Len(t, d.docs, outboxBatchLimit)
	require.LessOrEqual(t, len(d.bodies), 3)
	for _, item := range d.docs {
		require.Empty(t, item.FilePaths)
		require.Equal(t, syntheticPaths(60, 80)[59], item.Files[59].Path)
	}
	require.Empty(t, db.outbox)
}

func TestSyncerTrimsOneHugeFileTree(t *testing.T) {
	db := newFileTreeDB()
	d, s := newCappedDaemon(t, db)
	paths := syntheticPaths(100_000, 200)
	paths[0] = "---" // no searchable tokens
	small := db.add(0, "Small", syntheticPaths(300, 40))
	huge := db.add(1, "Huge", paths)
	d.index(huge, 5)
	db.queue("upsert", 0)
	db.queue("meta", 1)

	require.NoError(t, s.SyncOnce(context.Background()))

	got := d.docs[5]
	require.Equal(t, uint32(100_000), got.FilesCount, "the reported total stays true")
	require.Len(t, got.Files, l0MaxFileTokens+1)
	require.Equal(t, paths[l0MaxFileTokens], got.Files[l0MaxFileTokens].Path)
	require.Len(t, d.docs[d.ids[small]].Files, 300, "a document that fits is sent whole")
	require.False(t, s.pendingRebuild)
	require.Empty(t, db.outbox)
}

func TestSyncerLeavesUnsendableDocumentToRebuild(t *testing.T) {
	db := newFileTreeDB()
	d, s := newCappedDaemon(t, db)
	unsendable := strings.Repeat("n", l0BatchBytes)
	newKey := db.add(0, unsendable, nil)
	d.index(db.add(1, unsendable, nil), 1)
	db.torrents[1].BaseOK = false // hidden by the same change
	d.index(hex.EncodeToString(syntheticHash(2)), 2)
	okKey := db.add(3, "Ordinary", nil)
	db.queue("upsert", 0)
	db.queue("upsert", 1)
	db.queue("delete", 2)
	db.queue("upsert", 3)

	// The debt must be durable before the rows that carry it go.
	db.checkpointExecErr = fmt.Errorf("synthetic checkpoint failure")
	require.Error(t, s.SyncOnce(context.Background()))
	require.Len(t, db.outbox, 4)
	require.Zero(t, d.leases)
	require.False(t, d.granted[1], "revocations apply at once")
	require.False(t, d.granted[2])

	db.checkpointExecErr = nil
	require.NoError(t, s.SyncOnce(context.Background()))
	require.Empty(t, db.outbox)
	require.Equal(t, 1, d.leases)
	require.True(t, d.granted[d.ids[okKey]])
	require.NotContains(t, d.ids, newKey)
	var cp syncCheckpoint
	require.NoError(t, json.Unmarshal([]byte(db.kv[syncCheckpointKey]), &cp))
	require.True(t, cp.PendingRebuild)

	// After a restart the stored debt still leads to a rebuild that carries it.
	restarted := newSyncerWithDB(db, s.client, nil, s.cfg, NewMetrics(), nil)
	restarted.cfg.RebuildDebounce = 0
	require.NoError(t, restarted.SyncOnce(context.Background()))
	require.Len(t, d.streams, 2)
	require.Contains(t, string(d.streams[1]), newKey)
	require.False(t, restarted.pendingRebuild)
}

func TestSyncerPartialUpsertFailureKeepsRevocationsAndReplays(t *testing.T) {
	db := newFileTreeDB()
	d, s := newCappedDaemon(t, db)
	const n = 12
	for i := range n {
		db.add(i, "Synthetic", syntheticPaths(2048, 600)) // over 1 MB each
		db.queue("policy", i)                             // carries neither metadata nor counts on replay
	}
	d.index(hex.EncodeToString(syntheticHash(100)), 100)
	db.queue("delete", 100)
	d.fail = func(upsert int, _ L0UpsertRequest) (int, string) {
		if upsert == 2 {
			return http.StatusInternalServerError, `{"error":"synthetic"}`
		}
		return 0, ""
	}

	require.ErrorContains(t, s.SyncOnce(context.Background()), "synthetic")
	require.False(t, d.granted[100], "a failed insert must not hold back a revocation")
	first := len(d.docs)
	require.Greater(t, first, 0)
	require.Less(t, first, n)
	for id := range d.docs {
		require.True(t, d.granted[id] && d.counted[id], "confirmed inserts must be complete")
	}
	require.Len(t, db.outbox, n+1, "nothing may be acknowledged")
	require.Zero(t, d.leases, "the lease must not be renewed")

	d.fail = nil
	require.NoError(t, s.SyncOnce(context.Background()))
	require.Len(t, d.docs, n)
	for id := range d.docs {
		require.True(t, d.granted[id] && d.counted[id])
	}
	require.Empty(t, db.outbox)
	require.Equal(t, 1, d.leases)
}

func TestSyncerCapacityExhaustedMidwayServesConfirmedDocs(t *testing.T) {
	db := newFileTreeDB()
	d, s := newCappedDaemon(t, db)
	for i := range 12 {
		db.add(i, "Synthetic", syntheticPaths(2048, 600))
		db.queue("upsert", i)
	}
	d.fail = func(upsert int, _ L0UpsertRequest) (int, string) {
		if upsert > 1 {
			return http.StatusBadRequest, `{"error":"dynamic L0 capacity exhausted (max_doc_id=1)","code":"bad_request"}`
		}
		return 0, ""
	}
	require.NoError(t, s.SyncOnce(context.Background()))
	require.NotEmpty(t, d.docs)
	for id := range d.docs {
		require.True(t, d.granted[id])
	}
	require.Len(t, d.bodies, 2, "no point sending the rest")
	require.True(t, s.persistedPendingRebuild)
	require.Empty(t, db.outbox)
}

// The same traffic against the real sidecar, whose cap and file limit the
// constants mirror.
func TestSyncerRealDaemonLargeBacklog(t *testing.T) {
	bin := strings.TrimSpace(os.Getenv("DH_TMSD_BIN"))
	if bin == "" {
		t.Skip("DH_TMSD_BIN not set; skipping real dh-tmsd batch test")
	}
	dir := t.TempDir()
	sock := "unix://" + filepath.Join(dir, "d.sock")
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, "serve", "--db-root", filepath.Join(dir, "db"),
		"--wal-dir", filepath.Join(dir, "wal"), "--listen", sock, "--pg-lsn", "1", "--initial-lease-ms", "60000")
	cmd.Env = append(os.Environ(), "DH_TMS_AUTH_TOKEN=synthetic")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })

	cfg := Config{Mode: ReadModeServe, Endpoint: sock, AuthToken: "synthetic", Timeout: 5 * time.Second, LeaseTTL: time.Minute, RebuildDebounce: time.Hour}
	cli, err := NewClient(cfg)
	require.NoError(t, err)
	defer cli.Close()
	require.Eventually(t, func() bool { _, err := cli.Health(ctx); return err == nil }, 10*time.Second, 25*time.Millisecond)

	db := newFileTreeDB()
	gone := db.add(9000, "Synthetic.Gone", syntheticPaths(2, 40))
	s := newSyncerWithDB(db, cli, nil, cfg, NewMetrics(), nil)
	require.NoError(t, s.SyncOnce(ctx))
	eligible := func(key string) bool {
		resp, err := cli.HashLookup(ctx, HashLookupRequest{InfoHash: key, Tier: TierBase})
		require.NoError(t, err)
		return resp.Found && resp.Eligible
	}
	require.True(t, eligible(gone))

	db.torrents = nil
	db.queue("delete", 9000)
	hugePaths := syntheticPaths(100_000, 200)
	huge := db.add(0, "Synthetic.Huge", hugePaths)
	db.queue("upsert", 0)
	keys := []string{huge}
	for i := 1; i < outboxBatchLimit-1; i++ {
		keys = append(keys, db.add(i, fmt.Sprintf("Synthetic.Orbit.%04d", i), syntheticPaths(60, 80)))
		db.queue("upsert", i)
	}
	for _, pass := range []string{"insert", "edit"} {
		require.NoError(t, s.SyncOnce(ctx), pass)
		require.Empty(t, db.outbox, pass)
		h, err := cli.Health(ctx)
		require.NoError(t, err)
		require.Equal(t, len(keys), h.L0Count, pass)
		require.False(t, eligible(gone), pass)
		for i := range keys { // queue everything again as edits
			db.queue("meta", i)
		}
	}
	for _, key := range []string{keys[1], keys[len(keys)-1]} {
		require.True(t, eligible(key))
	}
	resp, err := cli.Hydrate(ctx, HydrateRequest{InfoHashes: []string{huge, keys[1]}, Tier: TierBase})
	require.NoError(t, err)
	require.Len(t, resp.Docs, 2)
	for _, doc := range resp.Docs {
		if doc.InfoHashV1 == huge {
			require.Equal(t, uint32(100_000), doc.FilesCount)
			require.Len(t, doc.Files, 256)
			require.Equal(t, hugePaths[255], doc.Files[255].Path)
		} else {
			require.Equal(t, uint32(60), doc.FilesCount)
			require.Len(t, doc.Files, 60)
			require.Equal(t, uint64(1_000_000), doc.Files[59].Size)
		}
	}
}
