package curation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/worker"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const defaultRefreshInterval = 15 * time.Second

// Store manages the active compiled curation policy, persisted in PostgreSQL
// key_values and hot-reloaded into an atomic in-memory snapshot.
type Store struct {
	dao             lazy.Lazy[*dao.Query]
	waker           *dhtms.SyncWaker
	logger          *zap.SugaredLogger
	refreshInterval time.Duration

	current   atomic.Pointer[CompiledPolicy]
	updatedAt atomic.Pointer[time.Time]
	source    atomic.Value // "default" or "database"
}

// NewStore builds a Store initialized with DefaultPolicy(). Call Refresh(ctx)
// or StartRefreshLoop(ctx) to hydrate from PostgreSQL.
func NewStore(query lazy.Lazy[*dao.Query], waker *dhtms.SyncWaker, logger *zap.SugaredLogger) *Store {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	} else {
		logger = logger.Named("curation")
	}
	cp, err := NormalizeAndCompile(DefaultPolicy())
	if err != nil {
		panic("curation: invalid built-in DefaultPolicy: " + err.Error())
	}
	s := &Store{
		dao:             query,
		waker:           waker,
		logger:          logger,
		refreshInterval: defaultRefreshInterval,
	}
	s.current.Store(cp)
	s.source.Store("default")
	return s
}

// Current returns the currently active compiled curation policy (never nil).
func (s *Store) Current() *CompiledPolicy {
	if s == nil {
		cp, _ := NormalizeAndCompile(DefaultPolicy())
		return cp
	}
	if cp := s.current.Load(); cp != nil {
		return cp
	}
	cp, _ := NormalizeAndCompile(DefaultPolicy())
	return cp
}

// PolicySnapshot describes the active policy and its provenance.
type PolicySnapshot struct {
	Policy    Policy     `json:"policy"`
	Source    string     `json:"source"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// Snapshot returns the current Policy together with storage provenance.
func (s *Store) Snapshot() PolicySnapshot {
	cp := s.Current()
	src, _ := s.source.Load().(string)
	if src == "" {
		src = "default"
	}
	return PolicySnapshot{
		Policy:    cp.Policy,
		Source:    src,
		UpdatedAt: s.updatedAt.Load(),
	}
}

// SetInMemory replaces the active compiled policy without persisting to PG.
// Intended for tests and offline tooling.
func (s *Store) SetInMemory(p Policy) (*CompiledPolicy, error) {
	cp, err := NormalizeAndCompile(p)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	s.current.Store(cp)
	s.updatedAt.Store(&now)
	s.source.Store("memory")
	return cp, nil
}

// Refresh loads curation_policy_v1 from PostgreSQL key_values if present.
// When no row exists, the compiled DefaultPolicy remains active.
func (s *Store) Refresh(ctx context.Context) error {
	if s == nil || s.dao == nil {
		return nil
	}
	q, err := s.dao.Get()
	if err != nil {
		return err
	}
	kv, err := q.KeyValue.WithContext(ctx).Where(q.KeyValue.Key.Eq(PolicyStoreName)).First()
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	var p Policy
	if err := json.Unmarshal([]byte(kv.Value), &p); err != nil {
		s.logger.Warnw("ignoring malformed curation policy in key_values", "err", err)
		return fmt.Errorf("curation: decode stored policy: %w", err)
	}
	cp, err := NormalizeAndCompile(p)
	if err != nil {
		s.logger.Warnw("ignoring invalid curation policy in key_values", "err", err)
		return err
	}
	ts := kv.UpdatedAt.UTC()
	s.current.Store(cp)
	s.updatedAt.Store(&ts)
	s.source.Store("database")
	return nil
}

// Save validates, compiles, persists to PostgreSQL key_values, and atomically
// activates p in memory.
func (s *Store) Save(ctx context.Context, p Policy) (PolicySnapshot, error) {
	cp, err := NormalizeAndCompile(p)
	if err != nil {
		return PolicySnapshot{}, err
	}
	raw, err := json.Marshal(cp.Policy)
	if err != nil {
		return PolicySnapshot{}, fmt.Errorf("curation: marshal policy: %w", err)
	}
	now := time.Now().UTC()
	if s.dao != nil {
		q, err := s.dao.Get()
		if err != nil {
			return PolicySnapshot{}, err
		}
		row := model.KeyValue{
			Key:       PolicyStoreName,
			Value:     string(raw),
			CreatedAt: now,
			UpdatedAt: now,
		}
		if err := q.KeyValue.WithContext(ctx).UnderlyingDB().Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "key"}},
			DoUpdates: clause.Assignments(map[string]any{
				"value":      string(raw),
				"updated_at": now,
			}),
		}).Create(&row).Error; err != nil {
			return PolicySnapshot{}, fmt.Errorf("curation: persist policy: %w", err)
		}
	}
	s.current.Store(cp)
	s.updatedAt.Store(&now)
	if s.dao != nil {
		s.source.Store("database")
	} else {
		s.source.Store("memory")
	}
	return s.Snapshot(), nil
}

// Worker returns the background policy-refresh worker. Registering it as a
// worker.Worker (rather than an eager fx.Lifecycle hook) ensures non-worker CLI
// commands such as --help, init, and config never dial PostgreSQL on startup.
func (s *Store) Worker() worker.Worker {
	var cancel context.CancelFunc
	done := make(chan struct{})
	return worker.NewWorker("curation", fx.Hook{
		OnStart: func(context.Context) error {
			ctx, c := context.WithCancel(context.Background())
			cancel = c
			go func() {
				defer close(done)
				if s == nil || s.dao == nil {
					return
				}
				runRefresh := func() {
					rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
					defer rcancel()
					if err := s.Refresh(rctx); err != nil && ctx.Err() == nil {
						s.logger.Debugw("curation policy refresh skipped", "err", err)
					}
				}
				runRefresh()
				interval := s.refreshInterval
				if interval <= 0 {
					interval = defaultRefreshInterval
				}
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						runRefresh()
					}
				}
			}()
			return nil
		},
		OnStop: func(ctx context.Context) error {
			if cancel != nil {
				cancel()
			}
			select {
			case <-done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
}

// StartRefreshLoop periodically reloads the policy from PostgreSQL until ctx
// is canceled so out-of-band updates take effect without restarts.
func (s *Store) StartRefreshLoop(ctx context.Context) {
	if s == nil || s.dao == nil {
		return
	}
	if err := s.Refresh(ctx); err != nil {
		s.logger.Debugw("initial curation policy refresh skipped", "err", err)
	}
	interval := s.refreshInterval
	if interval <= 0 {
		interval = defaultRefreshInterval
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				if err := s.Refresh(rctx); err != nil {
					s.logger.Debugw("periodic curation policy refresh failed", "err", err)
				}
				cancel()
			}
		}
	}()
}

// ActiveCurationHolds returns active curation hold counts grouped by reason.
func (s *Store) ActiveCurationHolds(ctx context.Context) (map[string]int64, int64, error) {
	counts := map[string]int64{}
	if s == nil || s.dao == nil {
		return counts, 0, nil
	}
	q, err := s.dao.Get()
	if err != nil {
		return counts, 0, err
	}
	type row struct {
		Reason string
		Count  int64
	}
	var rows []row
	if err := q.WithContext(ctx).Torrent.UnderlyingDB().Raw(`
		SELECT reason, COUNT(*) AS count
		FROM processor_publication_holds
		WHERE held = true AND reason LIKE 'curation:%'
		GROUP BY reason
		ORDER BY count DESC
	`).Scan(&rows).Error; err != nil {
		return counts, 0, err
	}
	var total int64
	for _, r := range rows {
		counts[r.Reason] = r.Count
		total += r.Count
	}
	return counts, total, nil
}
