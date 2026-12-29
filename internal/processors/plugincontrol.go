package processors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"golang.org/x/sys/unix"
)

// Operator control of the plugins directory: list its files, change one and
// apply it at once, and set the order of the whole stack.

var (
	ErrRevision            = errors.New("revision_conflict")
	ErrManagedByFile       = errors.New("managed_by_file")
	ErrPluginConflict      = errors.New("plugin_conflict")
	ErrFolderReadOnly      = errors.New("plugin_folder_read_only")
	ErrPublicationRequired = errors.New("publication_processor_required")
)

// pluginState belongs to the plugins directory. gate serializes everything
// that applies or writes its files.
type pluginState struct {
	gate     chan struct{}
	mu       sync.Mutex
	failures map[string]pluginFailure
}

// pluginFailure says why a revision of a file could not be applied.
type pluginFailure struct{ revision, reason string }

func (p *pluginState) setFailures(f map[string]pluginFailure) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failures = f
}

func (p *pluginState) setFailure(id string, f pluginFailure) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f.reason == "" {
		delete(p.failures, id)
		return
	}
	if p.failures == nil {
		p.failures = map[string]pluginFailure{}
	}
	p.failures[id] = f
}

func (p *pluginState) failure(id, revision string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f := p.failures[id]; f.revision == revision {
		return f.reason
	}
	return ""
}

var reasonCode = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// rejection reduces an error to the reason code that the operator API shows.
// Free text from a parser could quote a setting, so it never leaves the core.
func rejection(err error) string {
	if errors.Is(err, ErrRegistration) {
		reason := strings.TrimPrefix(err.Error(), ErrRegistration.Error()+": ")
		switch {
		case reason == "transport_failed" || reason == "bad_request" || reason == "invalid_content_type":
			return "service_unavailable"
		case reasonCode.MatchString(reason):
			return reason
		}
		return "invalid_configuration"
	}
	_, reason := errorCode(err)
	return reason
}

// PluginFolder lists the plugins directory and compares it with the registry.
func (s *Store) PluginFolder(ctx context.Context) (v1.PluginFolder, error) {
	out := v1.PluginFolder{
		Contract:            v1.PluginFilesContract,
		ObservedAt:          stamp(time.Now()),
		SyncIntervalSeconds: int(pluginSyncInterval.Seconds()),
		Plugins:             []v1.PluginFile{},
	}
	dir := s.cfg.PluginsDir
	if dir == "" {
		return out, nil
	}
	out.Enabled = true
	out.Directory = dir
	if abs, err := filepath.Abs(dir); err == nil {
		out.Directory = abs
	}
	files, err := scanPluginDir(dir)
	if err != nil {
		out.Error = "plugin_folder_unreadable"
		if errors.Is(err, os.ErrNotExist) {
			out.Error = "plugin_folder_missing"
		}
		return out, nil
	}
	out.Writable = unix.Access(dir, unix.W_OK) == nil
	entries, err := s.Entries(ctx)
	if err != nil {
		return out, err
	}
	for _, f := range files {
		out.Plugins = append(out.Plugins, s.pluginStatus(f, findEntry(entries, f.id)))
	}
	return out, nil
}

func findEntry(entries []Entry, id string) *Entry {
	if i := slices.IndexFunc(entries, func(e Entry) bool { return e.ID == id }); i >= 0 {
		return &entries[i]
	}
	return nil
}

func (s *Store) pluginStatus(f scannedPlugin, entry *Entry) v1.PluginFile {
	out := v1.PluginFile{ID: f.id, File: f.name, Revision: f.revision(), Valid: f.err == nil}
	if f.err != nil {
		out.Sync = v1.PluginInvalid
		out.Error = strings.ReplaceAll(f.err.Error(), filepath.Join(s.cfg.PluginsDir, f.name), f.name)
		return out
	}
	w := f.spec.Write()
	set := &v1.PluginSettings{
		Enabled: f.spec.Enabled, Driver: normalizedDriver(w.Driver), Endpoint: w.Endpoint, AuthEnv: w.AuthEnv,
		Mode: w.Mode, State: w.State, Priority: w.Priority, Selector: w.Selector, Learning: w.Learning,
		Configuration: w.Configuration, ConfigurationSchema: configurationSchema(w.Driver, v1.Manifest{}),
	}
	if set.Selector == nil {
		set.Selector = &v1.Selector{}
	}
	if set.Learning == nil {
		set.Learning = &v1.LearningConfig{}
	}
	out.PluginSettings = set
	if entry != nil {
		set.Registered = true
		set.Generation = entry.Generation
		set.ConfigurationSchema = configurationSchema(w.Driver, entry.Manifest)
	}
	set.SyncError = s.plugins.failure(f.id, out.Revision)
	owned := entry != nil && entry.Source == "file"
	switch {
	case set.SyncError != "":
		out.Sync = v1.PluginFailed
	case !f.spec.Enabled && !owned:
		out.Sync = v1.PluginDisabled
	case entry != nil && !owned && !f.spec.sameSettings(*entry):
		out.Sync = v1.PluginConflict
	case f.spec.Enabled && entry != nil && f.spec.sameSettings(*entry):
		out.Sync = v1.PluginInSync
	default:
		out.Sync = v1.PluginPending
	}
	return out
}

// ControlPlugin changes settings in a plugin file and applies the file at
// once. If the plugin cannot be registered with them, the file is put back.
func (s *Store) ControlPlugin(ctx context.Context, id string, c v1.PluginControl) (v1.PluginFile, error) {
	var none v1.PluginFile
	if s.cfg.PluginsDir == "" {
		return none, ErrAbsent
	}
	unlock, err := s.lockPlugins(ctx)
	if err != nil {
		return none, err
	}
	defer unlock()
	f, err := s.findPluginFile(id)
	if err != nil {
		return none, err
	}
	if f.revision() != c.ExpectedRevision {
		return none, ErrRevision
	}
	entries, err := s.Entries(ctx)
	if err != nil {
		return none, err
	}
	entry := findEntry(entries, id)
	if entry != nil && entry.Source != "file" {
		return none, ErrPluginConflict
	}
	if entry != nil && c.Enabled != nil && !*c.Enabled && s.publicationRequired(id) {
		return none, ErrPublicationRequired
	}
	changed, err := editPluginFile(f, c)
	if err != nil {
		return none, err
	}
	if err = replacePluginFile(f.spec.Path, f.data, changed.data); err != nil {
		return none, err
	}
	err = s.applyPluginFile(ctx, changed.spec, entry)
	if errors.Is(err, ErrConflict) {
		// Another instance that reads the same folder may have been faster.
		if entries, readErr := s.Entries(ctx); readErr == nil {
			if now := findEntry(entries, id); now != nil && changed.spec.Matches(*now) || now == nil && !changed.spec.Enabled {
				err = nil
			}
		}
	}
	// An unregistered plugin does not run, so pausing it needs no answer from
	// its service.
	paused := entry == nil && c.State != nil && *c.State == "paused" && c.Configuration == nil && errors.Is(err, ErrRegistration)
	switch {
	case err == nil:
		s.plugins.setFailure(id, pluginFailure{})
	case paused:
		s.plugins.setFailure(id, pluginFailure{revision: changed.revision(), reason: rejection(err)})
	default:
		return none, errors.Join(err, replacePluginFile(f.spec.Path, changed.data, f.data))
	}
	if entries, err = s.Entries(ctx); err != nil {
		return none, err
	}
	return s.pluginStatus(changed, findEntry(entries, id)), nil
}

func (s *Store) findPluginFile(id string) (scannedPlugin, error) {
	files, err := scanPluginDir(s.cfg.PluginsDir)
	if errors.Is(err, os.ErrNotExist) {
		return scannedPlugin{}, ErrAbsent
	}
	if err != nil {
		return scannedPlugin{}, err
	}
	invalid := false
	for _, f := range files {
		if f.id == id && f.err == nil {
			return f, nil
		}
		invalid = invalid || f.id == id
	}
	if invalid {
		return scannedPlugin{}, fmt.Errorf("%w: invalid_plugin_file", ErrRegistration)
	}
	return scannedPlugin{}, ErrAbsent
}

// Reorder gives the stack a new order. It permutes the priorities already in
// use, so a plugin that keeps its place keeps its generation, and execution
// generations never change. Files of the plugins directory follow.
func (s *Store) Reorder(ctx context.Context, w v1.OrderWrite) (v1.Order, error) {
	out := v1.Order{Contract: v1.OrderContract, Processors: []v1.OrderEntry{}}
	unlock, err := s.lockPlugins(ctx)
	if err != nil {
		return out, err
	}
	defer unlock()
	tx, err := s.begin(ctx)
	if err != nil {
		return out, err
	}
	defer rollback(tx)
	if _, err = tx.Exec(ctx, `SELECT epoch FROM processor_control WHERE singleton FOR UPDATE`); err != nil {
		return out, err
	}
	current, err := entries(ctx, tx)
	if err != nil {
		return out, err
	}
	if len(w.Order) != len(current) || len(w.ExpectedGenerations) != len(current) {
		return out, ErrConflict
	}
	stack := make([]Entry, 0, len(current))
	priorities := make([]int, 0, len(current))
	seen := map[string]bool{}
	for _, id := range w.Order {
		if seen[id] {
			return out, ErrControl
		}
		seen[id] = true
		entry := findEntry(current, id)
		if entry == nil || w.ExpectedGenerations[id] != entry.Generation {
			return out, ErrConflict
		}
		stack = append(stack, *entry)
		priorities = append(priorities, entry.Priority)
	}
	slices.Sort(priorities)
	if len(slices.Compact(slices.Clone(priorities))) != len(priorities) {
		// Equal priorities run in stage order, whatever was asked for here.
		for i := range priorities {
			priorities[i] = (i + 1) * 10
		}
	}
	hasCap, err := tableHasColumn(ctx, tx, "processor_registry", "safety_generation")
	if err != nil {
		return out, err
	}
	update := `UPDATE processor_registry SET generation=nextval('processor_registry_generation'),priority=$2,updated_at=clock_timestamp()`
	if hasCap {
		update += `,capability_write_seq=capability_write_seq+1`
	}
	var files []scannedPlugin
	for i, entry := range stack {
		if entry.Priority != priorities[i] {
			if err = tx.QueryRow(ctx, update+` WHERE id=$1 RETURNING generation`, entry.ID, priorities[i]).Scan(&entry.Generation); err != nil {
				return out, err
			}
			if entry.Source == "file" {
				f, err := s.findPluginFile(entry.ID)
				if err != nil {
					return out, err
				}
				changed, err := editPluginFile(f, v1.PluginControl{Priority: &priorities[i]})
				if err != nil {
					return out, err
				}
				files = append(files, f, changed)
			}
		}
		out.Processors = append(out.Processors, v1.OrderEntry{ID: entry.ID, Priority: priorities[i], Generation: entry.Generation})
	}
	written := 0
	restore := func(cause error) error {
		for ; written > 0; written -= 2 {
			before, after := files[written-2], files[written-1]
			cause = errors.Join(cause, replacePluginFile(before.spec.Path, after.data, before.data))
		}
		return cause
	}
	for ; written < len(files); written += 2 {
		if err = replacePluginFile(files[written].spec.Path, files[written].data, files[written+1].data); err != nil {
			return out, restore(err)
		}
	}
	if err = tx.Commit(ctx); err != nil && !s.ordered(out) {
		return out, restore(err)
	}
	return out, nil
}

// ordered finds out whether a commit without an answer took effect.
func (s *Store) ordered(want v1.Order) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	current, err := s.Entries(ctx)
	if err != nil {
		return false
	}
	return !slices.ContainsFunc(want.Processors, func(p v1.OrderEntry) bool {
		e := findEntry(current, p.ID)
		return e == nil || e.Generation != p.Generation
	})
}

// reconfigure replaces the configuration of an API-managed plugin, and any
// other supplied setting with it, through the checks of a registration.
func (s *Store) reconfigure(ctx context.Context, id string, c v1.RegistryControl) error {
	all, err := s.Entries(ctx)
	if err != nil {
		return err
	}
	entry := findEntry(all, id)
	switch {
	case entry == nil:
		return ErrAbsent
	case entry.Source == "file":
		return ErrManagedByFile
	case entry.Generation != c.ExpectedGeneration:
		return ErrConflict
	}
	if bytes.Equal(canonical(entry.Configuration), canonical(c.Configuration)) {
		c.Configuration = nil
		if c.State == nil && c.Mode == nil && c.Priority == nil && c.Selector == nil && c.Learning == nil {
			return nil
		}
		return s.control(ctx, id, c, "api")
	}
	w := v1.RegistryWrite{
		ExpectedGeneration: entry.Generation, Driver: entry.Driver, Endpoint: entry.Endpoint, AuthEnv: entry.AuthEnv,
		Mode: entry.Mode, State: entry.State, Priority: entry.Priority, Selector: entry.Selector, Learning: entry.Learning,
		Configuration: c.Configuration,
	}
	if normalizedDriver(entry.Driver) == v1.DriverHTTP {
		// New settings must not silently adopt another version of the service.
		w.ExpectedProcessor = &entry.Manifest.Processor
	}
	if c.State != nil {
		w.State = *c.State
	}
	if c.Mode != nil {
		w.Mode = *c.Mode
	}
	if c.Priority != nil {
		w.Priority = *c.Priority
	}
	if c.Selector != nil {
		w.Selector = c.Selector
	}
	if c.Learning != nil {
		w.Learning = c.Learning
	}
	_, err = s.Register(ctx, id, w)
	return err
}

// emptyJSON reports a configuration that is not a JSON object.
func emptyJSON(raw json.RawMessage) bool {
	return !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{"))
}
