package processors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/contentfilter"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"go.uber.org/zap"
)

var ErrConflict = errors.New("generation_conflict")
var ErrAbsent = errors.New("not_found")
var ErrStale = errors.New("stale_result")
var ErrCapacity = errors.New("queue_capacity")
var ErrRegistration = errors.New("registration_rejected")
var ErrControl = errors.New("invalid_control")

type Entry struct {
	ID                  string             `json:"id"`
	Generation          int64              `json:"generation"`
	ExecutionGeneration int64              `json:"execution_generation"`
	SafetyGeneration    int64              `json:"safety_generation,omitempty"`
	PolicyGeneration    int64              `json:"policy_generation,omitempty"`
	CoreGeneration      int64              `json:"core_generation,omitempty"`
	MMGLGeneration      int64              `json:"mmgl_generation,omitempty"`
	Driver              string             `json:"driver,omitempty"`
	Endpoint            string             `json:"endpoint"`
	AuthEnv             string             `json:"auth_env"`
	Mode                string             `json:"mode"`
	State               string             `json:"state"`
	Priority            int                `json:"priority"`
	Selector            *v1.Selector       `json:"selector,omitempty"`
	Learning            *v1.LearningConfig `json:"learning,omitempty"`
	Manifest            v1.Manifest        `json:"manifest"`
	Configuration       json.RawMessage    `json:"configuration"`
	// Source is "api" or "file" (plugins directory). Directory sync
	// only modifies "file" rows; see plugindir.go.
	Source string `json:"source,omitempty"`
	// LastError is the most recent Refresh error code; excluded from JSON
	// plan digests so transient health checks never alter PipelineRevision.
	LastError string `json:"-"`
}
type Step struct {
	Entry        Entry      `json:"entry"`
	Stage        v1.Stage   `json:"stage"`
	Capabilities []v1.Stage `json:"capabilities,omitempty"`
}

func (st Step) EffectiveCapabilities() []v1.Stage {
	if len(st.Capabilities) > 0 {
		return st.Capabilities
	}
	return []v1.Stage{st.Stage}
}

type Plan struct {
	Epoch      int64               `json:"epoch"`
	CorePolicy string              `json:"core_policy"`
	Steps      []Step              `json:"steps"`
	Admission  *v1.AdmissionPolicy `json:"admission,omitempty"`
}
type Store struct {
	logger           *zap.SugaredLogger
	plugins          pluginState
	filter           *contentfilter.Filter
	forbiddenTypes   map[string]bool
	noiseV2          bool
	altTitleMatch    bool
	singleEpisodeMax int64
	names            *namepolicy.Policy
	csam             csamblocklist.Manager
	active           atomic.Bool
	publication      serving.Config
	pool             lazy.Lazy[*pgxpool.Pool]
	cfg              Config
	policy           string
	transport        *Transport
	metrics          *Metrics
	dispatch         dispatchOrder
	// Resume points of the bounded outbox walks; a restart starts a new cycle.
	outboxCursor, refillCursor keyset
	payloadCursors             payloadCursorMap
	payloadDrainBackoff        time.Duration // defaultPayloadDrainBackoff outside tests
	scanHold                   time.Duration // scanHoldBound outside tests
	// The plan whose catch-up lap began at the start of the catalogue, and when
	// the next lap may start. Only Scan uses them.
	lap     string
	lapRest time.Time
	// Whether the workers need more than the last scan gave them, so that the
	// next one reads its sources ahead. Only the scan loop uses it.
	readAhead bool
	// wake holds one token per queued job, up to one per worker. hungry tells
	// the scan loop that a worker found the queue empty.
	wake, hungry chan struct{}
	requests     *coalescer
	slots        func() chan struct{} // see reserve
}

func NewStore(c Config, p lazy.Lazy[*pgxpool.Pool], policy string) (*Store, error) {
	if e := c.Validate(); e != nil {
		return nil, e
	}
	metrics := NewMetrics()
	transport := NewTransport(c.RequestTimeout)
	transport.CredentialDirectory = c.CredentialDirectory
	transport.onStrictFallback = func(endpoint string) {
		metrics.strictFallback.WithLabelValues(endpoint).Inc()
	}
	return &Store{dispatch: dispatchOrder{gate: make(chan struct{}, 1)}, plugins: pluginState{gate: make(chan struct{}, 1)}, pool: p, cfg: c, policy: policy, transport: transport, metrics: metrics, payloadDrainBackoff: defaultPayloadDrainBackoff, scanHold: scanHoldBound,
		wake: make(chan struct{}, c.Concurrency), hungry: make(chan struct{}, 1), requests: newCoalescer(),
		slots: sync.OnceValue(func() chan struct{} {
			n := c.Concurrency
			if pool, err := p.Get(); err == nil {
				n = min(n, max(1, int(pool.Config().MaxConns)/2))
			}
			return make(chan struct{}, n)
		}),
	}, nil
}

// SetLogger attaches a logger for background work (plugin directory
// sync). Optional; the store is silent without one.
func (s *Store) SetLogger(l *zap.SugaredLogger) { s.logger = l }

// SetCSAMBlocklist attaches the CSAM blocklist manager so post-storage
// processor CSAM exclusions and payload-proof leases enforce CSAM defenses.
func (s *Store) SetCSAMBlocklist(mgr csamblocklist.Manager) { s.csam = mgr }

// Transport returns the configured HTTP processor transport.
func (s *Store) Transport() *Transport { return s.transport }

func (s *Store) log() *zap.SugaredLogger {
	if s.logger != nil {
		return s.logger
	}
	return zap.NewNop().Sugar()
}
func digest(v any) string {
	b, e := json.Marshal(v)
	if e != nil {
		panic(e)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func canonical(raw []byte) json.RawMessage {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	b, _ := json.Marshal(v)
	return b
}
func (s *Store) begin(ctx context.Context) (pgx.Tx, error) {
	p, e := s.pool.Get()
	if e != nil {
		return nil, e
	}
	return p.Begin(ctx)
}
func rollback(tx pgx.Tx) {
	ctx, c := context.WithTimeout(context.Background(), time.Second)
	defer c()
	_ = tx.Rollback(ctx)
}

func tableHasColumn(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, table, column string) (bool, error) {
	rows, err := q.Query(ctx, `SELECT 1 FROM pg_attribute WHERE attrelid = $1::regclass AND attname = $2 AND NOT attisdropped`, table, column)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	has := rows.Next()
	return has, rows.Err()
}

func entries(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) ([]Entry, error) {
	hasCap, e := tableHasColumn(ctx, q, "processor_registry", "safety_generation")
	if e != nil {
		return nil, e
	}
	query := `SELECT id,generation,execution_generation,safety_generation,policy_generation,core_generation,mmgl_generation,driver,endpoint,auth_env,mode,state,priority,selector,learning,manifest,configuration,source,last_error FROM processor_registry ORDER BY priority,id`
	if !hasCap {
		query = `SELECT id,generation,execution_generation,execution_generation,execution_generation,execution_generation,execution_generation,driver,endpoint,auth_env,mode,state,priority,selector,learning,manifest,configuration,source,last_error FROM processor_registry ORDER BY priority,id`
	}
	rows, e := q.Query(ctx, query)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var x Entry
		var driver string
		var m, selRaw, learnRaw []byte
		if e = rows.Scan(&x.ID, &x.Generation, &x.ExecutionGeneration, &x.SafetyGeneration, &x.PolicyGeneration, &x.CoreGeneration, &x.MMGLGeneration, &driver, &x.Endpoint, &x.AuthEnv, &x.Mode, &x.State, &x.Priority, &selRaw, &learnRaw, &m, &x.Configuration, &x.Source, &x.LastError); e != nil {
			return nil, e
		}
		if driver != "" && driver != v1.DriverHTTP {
			x.Driver = driver
		}
		if len(selRaw) > 0 {
			var sel v1.Selector
			if json.Unmarshal(selRaw, &sel) == nil && !sel.IsEmpty() {
				x.Selector = &sel
			}
		}
		if len(learnRaw) > 0 {
			var learn v1.LearningConfig
			if json.Unmarshal(learnRaw, &learn) == nil && learn.Enabled {
				x.Learning = &learn
			}
		}
		if e = json.Unmarshal(m, &x.Manifest); e != nil {
			return nil, e
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func stageIndex(st v1.Stage) int {
	idx := slices.Index(v1.Stages, st)
	if idx < 0 {
		return len(v1.Stages)
	}
	return idx
}

func readPlan(ctx context.Context, tx pgx.Tx, policy string) (Plan, bool, error) {
	var p Plan
	p.CorePolicy = policy
	p.Steps = []Step{}
	if e := tx.QueryRow(ctx, `SELECT epoch FROM processor_control WHERE singleton FOR KEY SHARE`).Scan(&p.Epoch); e != nil {
		return p, false, e
	}
	admission, e := readAdmission(ctx, tx)
	if e != nil {
		return p, false, e
	}
	p.Admission = &admission
	es, e := entries(ctx, tx)
	if e != nil {
		return p, false, e
	}
	sort.SliceStable(es, func(i, j int) bool {
		if es[i].Priority != es[j].Priority {
			return es[i].Priority < es[j].Priority
		}
		var si, sj v1.Stage
		if len(es[i].Manifest.Capabilities) > 0 {
			si = es[i].Manifest.Capabilities[0]
		}
		if len(es[j].Manifest.Capabilities) > 0 {
			sj = es[j].Manifest.Capabilities[0]
		}
		if stageIndex(si) != stageIndex(sj) {
			return stageIndex(si) < stageIndex(sj)
		}
		return es[i].ID < es[j].ID
	})
	draining := false
	for _, entry := range es {
		if entry.State == "paused" || len(entry.Manifest.Capabilities) == 0 {
			continue
		}
		draining = draining || entry.State == "draining"
		entry.Generation = entry.ExecutionGeneration
		entry.State = "active"
		entry.LastError = ""
		st := Step{
			Entry: entry,
			Stage: entry.Manifest.Capabilities[0],
		}
		if len(entry.Manifest.Capabilities) > 1 {
			st.Capabilities = append([]v1.Stage{}, entry.Manifest.Capabilities...)
		}
		p.Steps = append(p.Steps, st)
	}
	return p, draining, nil
}
func (s *Store) Entries(ctx context.Context) ([]Entry, error) {
	p, e := s.pool.Get()
	if e != nil {
		return nil, e
	}
	return entries(ctx, p)
}
func validateWrite(w v1.RegistryWrite) error {
	driver := w.Driver
	if driver == "" {
		driver = v1.DriverHTTP
	}
	if reason := retiredBuiltinReason(driver, w.Learning); reason != "" {
		return errors.New(reason)
	}
	if !slices.Contains(v1.Drivers, driver) {
		return errors.New("invalid_driver")
	}
	if w.ExpectedGeneration < 0 || w.Priority < 0 || w.Priority > 1000 || (w.Mode != "shadow" && w.Mode != "apply") || (w.State != "active" && w.State != "paused" && w.State != "draining") {
		return errors.New("invalid_registration")
	}
	if err := w.Selector.Validate(); err != nil {
		return err
	}
	if err := w.Learning.Validate(); err != nil {
		return err
	}
	if driver == v1.DriverHTTP {
		return validateEndpoint(w.Endpoint, w.AuthEnv)
	}
	if w.Endpoint != "" || w.AuthEnv != "" {
		if w.Endpoint != "" {
			if err := validateEndpoint(w.Endpoint, w.AuthEnv); err != nil {
				return err
			}
		} else if !authName.MatchString(w.AuthEnv) {
			return errors.New("invalid_auth_reference")
		}
	}
	return nil
}
func (s *Store) Register(ctx context.Context, id string, w v1.RegistryWrite) (Entry, error) {
	return s.RegisterSource(ctx, id, w, "api")
}

// RegisterSource is Register with an explicit ownership source
// ("api" or "file"). Re-registering through one surface claims the
// registration for that surface.
func (s *Store) RegisterSource(ctx context.Context, id string, w v1.RegistryWrite, source string) (Entry, error) {
	if source != "api" && source != "file" {
		return Entry{}, fmt.Errorf("%w: invalid_source", ErrRegistration)
	}
	if e := validateWrite(w); e != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrRegistration, e)
	}
	driver := w.Driver
	if driver == "" {
		driver = v1.DriverHTTP
	}
	bounded, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	var m v1.Manifest
	var status v1.ServiceStatus
	var e error
	if driver == v1.DriverHTTP {
		m, status, e = s.transport.Inspect(bounded, w)
	} else {
		m, status, e = s.inspectBuiltin(bounded, id, w)
	}
	if e != nil {
		return Entry{}, fmt.Errorf("%w: %v", ErrRegistration, e)
	}
	if w.ExpectedProcessor != nil && *w.ExpectedProcessor != m.Processor {
		return Entry{}, fmt.Errorf("%w: expected_processor_mismatch", ErrRegistration)
	}
	if m.Processor.ID != id {
		return Entry{}, fmt.Errorf("%w: processor_id_mismatch", ErrRegistration)
	}
	tx, e := s.begin(ctx)
	if e != nil {
		return Entry{}, e
	}
	defer rollback(tx)
	if _, e = tx.Exec(ctx, `SELECT epoch FROM processor_control WHERE singleton FOR UPDATE`); e != nil {
		return Entry{}, e
	}
	hasCap, e := tableHasColumn(ctx, tx, "processor_registry", "safety_generation")
	if e != nil {
		return Entry{}, e
	}
	var current int64
	var prevEndpoint, prevMode, prevState string
	var prevSafetyGen, prevPolicyGen, prevCoreGen, prevMMGLGen, prevRevGen int64
	var prevCapsRaw, prevSelRaw, prevLearnRaw, prevCfgRaw, prevManRaw []byte
	if hasCap {
		e = tx.QueryRow(ctx, `SELECT generation,endpoint,mode,state,selector,learning,configuration,manifest,safety_generation,policy_generation,core_generation,mmgl_generation,revocation_generation,capability_digests FROM processor_registry WHERE id=$1 FOR UPDATE`, id).Scan(
			&current, &prevEndpoint, &prevMode, &prevState, &prevSelRaw, &prevLearnRaw, &prevCfgRaw, &prevManRaw,
			&prevSafetyGen, &prevPolicyGen, &prevCoreGen, &prevMMGLGen, &prevRevGen, &prevCapsRaw,
		)
	} else {
		e = tx.QueryRow(ctx, `SELECT generation,endpoint,mode,state,selector,learning,configuration,manifest FROM processor_registry WHERE id=$1 FOR UPDATE`, id).Scan(
			&current, &prevEndpoint, &prevMode, &prevState, &prevSelRaw, &prevLearnRaw, &prevCfgRaw, &prevManRaw,
		)
	}
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return Entry{}, e
	}
	if current != w.ExpectedGeneration {
		return Entry{}, ErrConflict
	}
	var n int
	if e = tx.QueryRow(ctx, `SELECT count(*) FROM processor_registry`).Scan(&n); e != nil {
		return Entry{}, e
	}
	if current == 0 && n >= 16 {
		return Entry{}, ErrCapacity
	}
	var gen int64
	if e = tx.QueryRow(ctx, `SELECT nextval('processor_registry_generation')`).Scan(&gen); e != nil {
		return Entry{}, e
	}
	mb, _ := json.Marshal(m)
	ob, _ := json.Marshal(status)
	config := canonical(w.Configuration)
	selBytes := []byte(`{}`)
	var selPtr *v1.Selector
	if !w.Selector.IsEmpty() {
		selBytes, _ = json.Marshal(w.Selector)
		selCopy := *w.Selector
		selPtr = &selCopy
	}
	learnBytes := []byte(`{"enabled":false}`)
	var learnPtr *v1.LearningConfig
	if w.Learning != nil && w.Learning.Enabled {
		learnBytes, _ = json.Marshal(w.Learning)
		learnCopy := *w.Learning
		learnPtr = &learnCopy
	}
	var prevDigests v1.CapabilityDigests
	if len(prevCapsRaw) > 0 {
		_ = json.Unmarshal(prevCapsRaw, &prevDigests)
	}
	var prevManifest v1.Manifest
	if len(prevManRaw) > 0 {
		_ = json.Unmarshal(prevManRaw, &prevManifest)
	}
	scopeUnchanged := current > 0 &&
		prevMode == w.Mode &&
		prevState == w.State &&
		string(canonical(prevSelRaw)) == string(canonical(selBytes)) &&
		string(canonical(prevLearnRaw)) == string(canonical(learnBytes)) &&
		string(canonical(prevCfgRaw)) == string(canonical(config)) &&
		slices.Contains(prevManifest.Capabilities, v1.Policy) == slices.Contains(m.Capabilities, v1.Policy)
	newDigests := m.Processor.CapabilityDigests
	safetyGen, policyGen, coreGen, mmglGen, revGen := computeCapabilityGenerations(
		gen,
		[4]int64{prevSafetyGen, prevPolicyGen, prevCoreGen, prevMMGLGen},
		prevRevGen,
		prevDigests,
		newDigests,
		scopeUnchanged,
	)
	capBytes := []byte(`{}`)
	if !newDigests.IsEmpty() {
		capBytes, _ = json.Marshal(newDigests)
	}
	if hasCap {
		_, e = tx.Exec(ctx, `INSERT INTO processor_registry(id,generation,execution_generation,safety_generation,policy_generation,core_generation,mmgl_generation,revocation_generation,capability_write_seq,capability_digests,driver,endpoint,auth_env,mode,state,priority,selector,learning,manifest,configuration,observed,observed_at,execution_started_at,source) VALUES($1,$2,$2,$3,$4,$5,$6,$7,1,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,clock_timestamp(),clock_timestamp(),$20)
 ON CONFLICT(id) DO UPDATE SET generation=$2,execution_generation=$2,safety_generation=$3,policy_generation=$4,core_generation=$5,mmgl_generation=$6,revocation_generation=$7,capability_write_seq=processor_registry.capability_write_seq+1,capability_digests=$8,driver=$9,endpoint=$10,auth_env=$11,mode=$12,state=$13,priority=$14,selector=$15,learning=$16,manifest=$17,configuration=$18,observed=$19,observed_at=clock_timestamp(),execution_started_at=clock_timestamp(),last_error='',updated_at=clock_timestamp(),source=$20`, id, gen, safetyGen, policyGen, coreGen, mmglGen, revGen, string(capBytes), driver, w.Endpoint, w.AuthEnv, w.Mode, w.State, w.Priority, string(selBytes), string(learnBytes), string(mb), string(config), string(ob), source)
	} else {
		safetyGen, policyGen, coreGen, mmglGen = gen, gen, gen, gen
		_, e = tx.Exec(ctx, `INSERT INTO processor_registry(id,generation,execution_generation,driver,endpoint,auth_env,mode,state,priority,selector,learning,manifest,configuration,observed,observed_at,execution_started_at,source) VALUES($1,$2,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,clock_timestamp(),clock_timestamp(),$14)
 ON CONFLICT(id) DO UPDATE SET generation=$2,execution_generation=$2,driver=$3,endpoint=$4,auth_env=$5,mode=$6,state=$7,priority=$8,selector=$9,learning=$10,manifest=$11,configuration=$12,observed=$13,observed_at=clock_timestamp(),execution_started_at=clock_timestamp(),last_error='',updated_at=clock_timestamp(),source=$14`, id, gen, driver, w.Endpoint, w.AuthEnv, w.Mode, w.State, w.Priority, string(selBytes), string(learnBytes), string(mb), string(config), string(ob), source)
	}
	if e != nil {
		return Entry{}, e
	}
	if e = invalidate(ctx, tx); e != nil {
		return Entry{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Entry{}, e
	}
	if s.transport != nil {
		s.transport.ClearStrictEndpoint(w.Endpoint)
		if prevEndpoint != "" && prevEndpoint != w.Endpoint {
			s.transport.ClearStrictEndpoint(prevEndpoint)
		}
	}
	s.active.Store(true)
	entryDriver := ""
	if driver != v1.DriverHTTP {
		entryDriver = driver
	}
	return Entry{
		ID:                  id,
		Generation:          gen,
		ExecutionGeneration: gen,
		SafetyGeneration:    safetyGen,
		PolicyGeneration:    policyGen,
		CoreGeneration:      coreGen,
		MMGLGeneration:      mmglGen,
		Driver:              entryDriver,
		Endpoint:            w.Endpoint,
		AuthEnv:             w.AuthEnv,
		Mode:                w.Mode,
		State:               w.State,
		Priority:            w.Priority,
		Selector:            selPtr,
		Learning:            learnPtr,
		Manifest:            m,
		Configuration:       config,
		Source:              source,
	}, nil
}
func invalidate(ctx context.Context, tx pgx.Tx) error {
	return invalidateFor(ctx, tx, "registry_changed")
}
func invalidateFor(ctx context.Context, tx pgx.Tx, reason string) error {
	if _, e := tx.Exec(ctx, `UPDATE processor_control SET epoch=epoch+1,scan_after=''::bytea,updated_at=clock_timestamp() WHERE singleton`); e != nil {
		return e
	}
	_, e := tx.Exec(ctx, `WITH invalidated AS (
 UPDATE processor_jobs SET state='stale',reason=$1,lease_until=NULL,finished_at=clock_timestamp()
 WHERE state IN('queued','deferred','leased') RETURNING job_id,lease_generation)
 UPDATE processor_attempts a SET finished_at=clock_timestamp(),outcome='unknown',reason=$1
 FROM invalidated j WHERE a.job_id=j.job_id AND a.lease_generation=j.lease_generation AND a.finished_at IS NULL`, reason)
	return e
}

// Control changes settings of a plugin that is registered through the API.
func (s *Store) Control(ctx context.Context, id string, c v1.RegistryControl) error {
	if c.Configuration != nil {
		return s.reconfigure(ctx, id, c)
	}
	return s.control(ctx, id, c, "api")
}

// control is Control for the owner of the registration, "api" or "file".
func (s *Store) control(ctx context.Context, id string, c v1.RegistryControl, source string) error {
	if c.Priority != nil && (*c.Priority < 0 || *c.Priority > 1000) {
		return ErrControl
	}
	if c.Selector != nil {
		if err := c.Selector.Validate(); err != nil {
			return ErrControl
		}
	}
	if c.Learning != nil {
		if err := c.Learning.Validate(); err != nil {
			return ErrControl
		}
	}
	tx, e := s.begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	if _, e = tx.Exec(ctx, `SELECT epoch FROM processor_control WHERE singleton FOR UPDATE`); e != nil {
		return e
	}
	var gen, execGen int64
	var state, mode, driver, owner string
	var priority int
	var selRaw, learnRaw []byte
	e = tx.QueryRow(ctx, `SELECT generation,execution_generation,state,mode,priority,selector,learning,driver,source FROM processor_registry WHERE id=$1 FOR UPDATE`, id).Scan(&gen, &execGen, &state, &mode, &priority, &selRaw, &learnRaw, &driver, &owner)
	if errors.Is(e, pgx.ErrNoRows) {
		return ErrAbsent
	}
	if e != nil {
		return e
	}
	if owner == "file" && source != "file" {
		return ErrManagedByFile
	}
	if c.ExpectedGeneration != gen {
		return ErrConflict
	}
	newState, newMode := state, mode
	if c.State != nil {
		newState = *c.State
	}
	if c.Mode != nil {
		newMode = *c.Mode
	}
	newPriority := priority
	if c.Priority != nil {
		newPriority = *c.Priority
	}
	if (newState != "active" && newState != "paused" && newState != "draining") || (newMode != "shadow" && newMode != "apply") {
		return ErrControl
	}
	newSel := selRaw
	if c.Selector != nil {
		if c.Selector.IsEmpty() {
			newSel = []byte(`{}`)
		} else {
			newSel, _ = json.Marshal(c.Selector)
		}
	}
	newLearn := learnRaw
	if c.Learning != nil {
		newLearn, _ = json.Marshal(c.Learning)
	}
	var learning v1.LearningConfig
	if len(newLearn) > 0 {
		_ = json.Unmarshal(newLearn, &learning)
	}
	if newState != "paused" {
		if reason := retiredBuiltinReason(driver, &learning); reason != "" {
			return fmt.Errorf("%w: %s", ErrControl, reason)
		}
	}
	if e = tx.QueryRow(ctx, `SELECT nextval('processor_registry_generation')`).Scan(&gen); e != nil {
		return e
	}
	// Drain/resume and priority changes affect future plans only. A mode,
	// selector, feedback configuration, or pause transition cancels execution and creates a fresh
	// immutable execution generation.
	changed := mode != newMode || state == "paused" && newState != "paused" || state != "paused" && newState == "paused" || string(canonical(selRaw)) != string(canonical(newSel)) || string(canonical(learnRaw)) != string(canonical(newLearn))
	if changed {
		execGen = gen
		if e = invalidate(ctx, tx); e != nil {
			return e
		}
	}
	hasCap, e := tableHasColumn(ctx, tx, "processor_registry", "safety_generation")
	if e != nil {
		return e
	}
	if hasCap {
		_, e = tx.Exec(ctx, `UPDATE processor_registry SET generation=$2,execution_generation=$3,
 safety_generation=CASE WHEN execution_generation<>$3 THEN $3 ELSE safety_generation END,
 policy_generation=CASE WHEN execution_generation<>$3 THEN $3 ELSE policy_generation END,
 core_generation=CASE WHEN execution_generation<>$3 THEN $3 ELSE core_generation END,
 mmgl_generation=CASE WHEN execution_generation<>$3 THEN $3 ELSE mmgl_generation END,
 revocation_generation=CASE WHEN execution_generation<>$3 THEN GREATEST(revocation_generation,$3) ELSE revocation_generation END,
 capability_write_seq=capability_write_seq+1,
 state=$4,mode=$5,priority=$6,selector=$7,learning=$8,
 execution_started_at=CASE WHEN execution_generation<>$3 THEN clock_timestamp() ELSE execution_started_at END,updated_at=clock_timestamp() WHERE id=$1`, id, gen, execGen, newState, newMode, newPriority, string(newSel), string(newLearn))
	} else {
		_, e = tx.Exec(ctx, `UPDATE processor_registry SET generation=$2,execution_generation=$3,state=$4,mode=$5,priority=$6,selector=$7,learning=$8,
 execution_started_at=CASE WHEN execution_generation<>$3 THEN clock_timestamp() ELSE execution_started_at END,updated_at=clock_timestamp() WHERE id=$1`, id, gen, execGen, newState, newMode, newPriority, string(newSel), string(newLearn))
	}
	if e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func (s *Store) Remove(ctx context.Context, id string, gen int64) error {
	tx, e := s.begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	if _, e = tx.Exec(ctx, `SELECT epoch FROM processor_control WHERE singleton FOR UPDATE`); e != nil {
		return e
	}
	tag, e := tx.Exec(ctx, `DELETE FROM processor_registry WHERE id=$1 AND generation=$2`, id, gen)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	if e = invalidate(ctx, tx); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func (s *Store) Cancel(ctx context.Context, id string) (string, error) {
	p, e := s.pool.Get()
	if e != nil {
		return "", e
	}
	_, e = p.Exec(ctx, `WITH canceled AS (
 UPDATE processor_jobs SET state='canceled',reason='operator_canceled',lease_until=NULL,finished_at=clock_timestamp()
 WHERE job_id=$1 AND state IN('queued','deferred','leased') RETURNING job_id,lease_generation)
 UPDATE processor_attempts a SET finished_at=clock_timestamp(),outcome='unknown',reason='operator_canceled'
 FROM canceled j WHERE a.job_id=j.job_id AND a.lease_generation=j.lease_generation AND a.finished_at IS NULL`, id)
	if e != nil {
		return "", e
	}
	var state string
	e = p.QueryRow(ctx, `SELECT state FROM processor_jobs WHERE job_id=$1`, id).Scan(&state)
	return state, e
}
func sortFiles(files []v1.File) {
	sort.Slice(files, func(i, j int) bool {
		if files[i].Path == files[j].Path {
			return files[i].Size < files[j].Size
		}
		return files[i].Path < files[j].Path
	})
}
func (s *Store) String() string {
	return fmt.Sprintf("optional processors (capacity %d)", s.cfg.QueueCapacity)
}

// computeCapabilityGenerations advances capability and revocation generations fail-closed.
// If processor scope (mode, state, selector, configuration, learning, or policy capability)
// changed, all capability generations and revocation_generation advance to nextGen so prior
// approvals are revoked immediately. Otherwise, revocation_generation is preserved (enabling
// controlled blue/green artifact pin rollouts) and each capability generation stays pinned
// only when its digest is non-empty and unchanged on both manifests.
func computeCapabilityGenerations(nextGen int64, prevGens [4]int64, prevRevGen int64, prev, next v1.CapabilityDigests, scopeUnchanged bool) (safetyGen, policyGen, coreGen, mmglGen, revGen int64) {
	if !scopeUnchanged {
		rev := nextGen
		if prevRevGen > rev {
			rev = prevRevGen
		}
		return nextGen, nextGen, nextGen, nextGen, rev
	}
	rev := prevRevGen
	if rev <= 0 {
		rev = nextGen
	}
	// If a previously declared safety or policy digest explicitly changed, advance
	// revocation_generation fail-closed so even a pinned previous-artifact cannot
	// bypass an intentional safety or policy revocation! (Transitioning from an
	// un-digested legacy manifest preserves rev for controlled blue/green cutover.)
	if (prev.SafetyDigest != "" && prev.SafetyDigest != next.SafetyDigest) ||
		(prev.PolicyDigest != "" && prev.PolicyDigest != next.PolicyDigest) {
		if nextGen > rev {
			rev = nextGen
		}
	}
	pick := func(prevG int64, oldD, newD string) int64 {
		if prevG > 0 && oldD != "" && oldD == newD {
			return prevG
		}
		return nextGen
	}
	return pick(prevGens[0], prev.SafetyDigest, next.SafetyDigest),
		pick(prevGens[1], prev.PolicyDigest, next.PolicyDigest),
		pick(prevGens[2], prev.CoreDigest, next.CoreDigest),
		pick(prevGens[3], prev.MMGLDigest, next.MMGLDigest),
		rev
}
