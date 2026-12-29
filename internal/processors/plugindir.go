package processors

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"gopkg.in/yaml.v3"
)

// Plugin files are the drag-in interface over the processor registry.
// A file named `<id>.plugin.yml` in the plugins directory (config
// `processors.plugins_dir`, env PROCESSORS_PLUGINS_DIR, default
// "plugins") declares one processor registration:
//
//	id: my-filter            # optional; defaults to the file name
//	driver: builtin/filter-list
//	mode: shadow             # shadow (default) or apply
//	priority: 100
//	configuration: {reason: adult}
//
// The processors worker reconciles the directory into the registry
// every 30 seconds: dropping a file in registers the plugin, editing
// it updates the registration, deleting it (or setting
// `enabled: false`) deregisters it — no rebuild, no restart, no API
// call. Registrations created through the operator API are never
// modified or removed by directory sync; if a file claims an ID the
// API already owns with different settings, the file is skipped and
// the conflict is logged. Ownership is the registration's own source
// ("file" or "api"), so it survives a restart.
//
// Two things never deregister a plugin: a directory that is missing or
// unreadable, and the processor that the serving policy requires, whose
// approvals would be lost. The latter is removed through the API only.

const defaultPluginPriority = 100
const maxPluginFiles = 64
const pluginSyncInterval = 30 * time.Second

var pluginIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,95}$`)

// declaredID finds the ID of a file that does not parse.
var declaredID = regexp.MustCompile(`(?m)^["']?id["']?[ \t]*:[ \t]+["']?([a-zA-Z0-9][a-zA-Z0-9._+-]{0,95})`)

// PluginFile is one parsed `<id>.plugin.yml` declaration.
type PluginFile struct {
	ID       string
	Path     string
	Enabled  bool
	write    v1.RegistryWrite
	selector *v1.Selector
	learning *v1.LearningConfig
}

type pluginFileYAML struct {
	ID            string         `yaml:"id"`
	Enabled       *bool          `yaml:"enabled"`
	Driver        string         `yaml:"driver"`
	Endpoint      string         `yaml:"endpoint"`
	Mode          string         `yaml:"mode"`
	State         string         `yaml:"state"`
	Priority      *int           `yaml:"priority"`
	AuthEnv       string         `yaml:"auth_env"`
	Selector      map[string]any `yaml:"selector"`
	Learning      map[string]any `yaml:"learning"`
	Configuration map[string]any `yaml:"configuration"`
}

func pluginIDFromPath(path string) string {
	base := filepath.Base(path)
	for _, suffix := range []string{".plugin.yml", ".plugin.yaml"} {
		if strings.HasSuffix(base, suffix) {
			return strings.TrimSuffix(base, suffix)
		}
	}
	return base
}

// ParsePluginFile reads and validates one plugin declaration. Unknown
// keys are an error: a misspelled setting must fail loudly here rather
// than be silently ignored at runtime.
func ParsePluginFile(path string) (PluginFile, error) {
	data, err := readPluginFile(path)
	if err != nil {
		return PluginFile{}, err
	}
	return parsePluginFile(path, data)
}

func readPluginFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) > 64*1024 {
		return nil, fmt.Errorf("%s: plugin file exceeds 64 KiB", path)
	}
	return data, nil
}

func parsePluginFile(path string, data []byte) (PluginFile, error) {
	var raw pluginFileYAML
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return PluginFile{}, fmt.Errorf("%s: %w", path, err)
	}

	id := raw.ID
	if id == "" {
		id = pluginIDFromPath(path)
	}
	if !pluginIDPattern.MatchString(id) {
		return PluginFile{}, fmt.Errorf("%s: invalid plugin id %q", path, id)
	}

	mode := raw.Mode
	if mode == "" {
		mode = "shadow"
	}
	if mode != "shadow" && mode != "apply" {
		return PluginFile{}, fmt.Errorf("%s: mode must be shadow or apply, got %q", path, raw.Mode)
	}
	state := raw.State
	if state == "" {
		state = "active"
	}
	priority := defaultPluginPriority
	if raw.Priority != nil {
		priority = *raw.Priority
	}
	enabled := true
	if raw.Enabled != nil {
		enabled = *raw.Enabled
	}

	config := raw.Configuration
	if config == nil {
		config = map[string]any{}
	}
	configJSON, err := json.Marshal(config)
	if err != nil {
		return PluginFile{}, fmt.Errorf("%s: configuration: %w", path, err)
	}
	var plainConfig any
	if err := json.Unmarshal(configJSON, &plainConfig); err != nil || containsCredentials(plainConfig) {
		return PluginFile{}, fmt.Errorf("%s: configuration must not contain credentials; name a variable in auth_env", path)
	}

	var selector *v1.Selector
	if raw.Selector != nil {
		selJSON, err := json.Marshal(raw.Selector)
		if err != nil {
			return PluginFile{}, fmt.Errorf("%s: selector: %w", path, err)
		}
		selector = &v1.Selector{}
		if err := v1.Decode(selJSON, selector); err != nil {
			return PluginFile{}, fmt.Errorf("%s: selector: %w", path, err)
		}
	}

	var learning *v1.LearningConfig
	if raw.Learning != nil {
		learnJSON, err := json.Marshal(raw.Learning)
		if err != nil {
			return PluginFile{}, fmt.Errorf("%s: learning: %w", path, err)
		}
		learning = &v1.LearningConfig{}
		if err := v1.Decode(learnJSON, learning); err != nil {
			return PluginFile{}, fmt.Errorf("%s: learning: %w", path, err)
		}
	}

	spec := PluginFile{
		ID:      id,
		Path:    path,
		Enabled: enabled,
		write: v1.RegistryWrite{
			Driver:        raw.Driver,
			Endpoint:      raw.Endpoint,
			Mode:          mode,
			State:         state,
			Priority:      priority,
			Selector:      selector,
			Learning:      learning,
			Configuration: configJSON,
			AuthEnv:       raw.AuthEnv,
		},
		selector: selector,
		learning: learning,
	}
	if err := validateWrite(spec.write); err != nil {
		return PluginFile{}, fmt.Errorf("%s: %w", path, err)
	}
	return spec, nil
}

// Write returns the registry write this file declares.
func (f PluginFile) Write() v1.RegistryWrite { return f.write }

func normalizedDriver(driver string) string {
	if driver == "" {
		return v1.DriverHTTP
	}
	return driver
}

// Matches reports whether the registry entry already carries exactly
// the deployment settings this file declares.
func (f PluginFile) Matches(e Entry) bool {
	return e.Source == "file" && e.LastError != "service_identity_mismatch" && f.sameSettings(e)
}

func (f PluginFile) sameSettings(e Entry) bool {
	return f.sameDeployment(e) &&
		e.Mode == f.write.Mode &&
		e.State == f.write.State &&
		e.Priority == f.write.Priority &&
		sameSelector(e.Selector, f.selector) &&
		sameLearning(e.Learning, f.learning)
}

// sameDeployment ignores the settings that Control can change without
// registering the plugin again.
func (f PluginFile) sameDeployment(e Entry) bool {
	return e.ID == f.ID &&
		normalizedDriver(e.Driver) == normalizedDriver(f.write.Driver) &&
		e.Endpoint == f.write.Endpoint &&
		e.AuthEnv == f.write.AuthEnv &&
		bytes.Equal(canonical(e.Configuration), canonical(f.write.Configuration))
}

func sameSelector(a, b *v1.Selector) bool {
	if a.IsEmpty() || b.IsEmpty() {
		return a.IsEmpty() && b.IsEmpty()
	}
	return digest(a) == digest(b)
}

// The registry keeps no settings of a switched-off learning section.
func sameLearning(a, b *v1.LearningConfig) bool {
	aOn, bOn := a != nil && a.Enabled, b != nil && b.Enabled
	if !aOn || !bOn {
		return aOn == bOn
	}
	return digest(a) == digest(b)
}

// LoadPluginDir parses every `*.plugin.yml`/`*.plugin.yaml` in dir. A
// missing directory is an empty result, not an error. Files that fail
// to parse are skipped and reported in the returned error; valid
// files are still returned.
func LoadPluginDir(dir string) ([]PluginFile, error) {
	if dir == "" {
		return nil, nil
	}
	files, err := scanPluginDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var specs []PluginFile
	var errs []error
	for _, f := range files {
		if f.err != nil {
			errs = append(errs, f.err)
			continue
		}
		specs = append(specs, f.spec)
	}
	return specs, errors.Join(errs...)
}

// scannedPlugin is one plugin file as found on disk. When the file does not
// parse, id is what it seems to declare, or its name if guessed is set.
type scannedPlugin struct {
	id, name string
	data     []byte
	spec     PluginFile
	err      error
	guessed  bool
}

func (f scannedPlugin) revision() string {
	sum := sha256.Sum256(f.data)
	return hex.EncodeToString(sum[:])
}

func scanPluginDir(dir string) ([]scannedPlugin, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, e := range entries {
		if name := e.Name(); !e.IsDir() && (strings.HasSuffix(name, ".plugin.yml") || strings.HasSuffix(name, ".plugin.yaml")) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	files := make([]scannedPlugin, 0, len(names))
	first := map[string]int{}
	for i, name := range names {
		path := filepath.Join(dir, name)
		f := scannedPlugin{name: name, id: pluginIDFromPath(path)}
		if i >= maxPluginFiles {
			f.err = fmt.Errorf("%s: more than %d plugin files", path, maxPluginFiles)
			f.guessed = true
			files = append(files, f)
			continue
		}
		if f.data, f.err = readPluginFile(path); f.err == nil {
			f.spec, f.err = parsePluginFile(path, f.data)
		}
		if f.err != nil {
			f.guessed = true
			if m := declaredID.FindSubmatch(f.data); m != nil {
				f.id, f.guessed = string(m[1]), false
			}
		} else {
			f.id = f.spec.ID
			if at, dup := first[f.id]; dup {
				// Neither file wins: which one is meant is not for the name to say.
				f.err = fmt.Errorf("%s: duplicate plugin id %q also declared in %s", path, f.id, files[at].name)
				if files[at].err == nil {
					files[at].err = fmt.Errorf("%s: duplicate plugin id %q also declared in %s", filepath.Join(dir, files[at].name), f.id, name)
				}
			} else {
				first[f.id] = len(files)
			}
		}
		files = append(files, f)
	}
	return files, nil
}

// lockPlugins lets one folder sync or operator change work on the files at a time.
func (s *Store) lockPlugins(ctx context.Context) (func(), error) {
	select {
	case s.plugins.gate <- struct{}{}:
		return func() { <-s.plugins.gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SyncPluginDir reconciles the plugins directory into the registry.
// It is safe to call repeatedly; unchanged files cause no registry
// writes.
func (s *Store) SyncPluginDir(ctx context.Context) error {
	dir := s.cfg.PluginsDir
	if dir == "" {
		return nil
	}
	unlock, err := s.lockPlugins(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	files, err := scanPluginDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	current, err := s.Entries(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]Entry, len(current))
	for _, e := range current {
		byID[e.ID] = e
	}

	var errs []error
	failures := map[string]pluginFailure{}
	// An unreadable file keeps its plugin: a typo while editing must not
	// deregister it. If it does not even show its ID, as while an editor is
	// writing it, nothing is deregistered for lack of a file.
	keep := map[string]bool{}
	unclear := false
	for _, f := range files {
		if f.err != nil {
			errs = append(errs, f.err)
			keep[f.id] = true
			unclear = unclear || f.guessed
			continue
		}
		var entry *Entry
		if e, exists := byID[f.id]; exists {
			entry = &e
			if e.Source != "file" {
				if f.spec.Enabled && !f.spec.sameSettings(e) {
					s.log().Warnw("plugin file conflicts with API-managed registration; file skipped",
						"plugin", f.id, "file", f.spec.Path)
				}
				continue
			}
		}
		keep[f.id] = true
		if err := s.applyPluginFile(ctx, f.spec, entry); err != nil {
			errs = append(errs, fmt.Errorf("plugin %s (%s): %w", f.id, f.spec.Path, err))
			failures[f.id] = pluginFailure{revision: f.revision(), reason: rejection(err)}
		}
	}
	for _, e := range current {
		if e.Source != "file" || keep[e.ID] || unclear {
			continue
		}
		if err := s.removeFilePlugin(ctx, e); err != nil {
			errs = append(errs, fmt.Errorf("plugin %s deregister: %w", e.ID, err))
		}
	}
	s.plugins.setFailures(failures)
	return errors.Join(errs...)
}

// applyPluginFile makes the registration carry the file's settings. entry is
// the file-managed registration of the same ID, or nil.
func (s *Store) applyPluginFile(ctx context.Context, f PluginFile, entry *Entry) error {
	if !f.Enabled {
		if entry == nil {
			return nil
		}
		return s.removeFilePlugin(ctx, *entry)
	}
	if entry == nil {
		_, err := s.RegisterSource(ctx, f.ID, f.Write(), "file")
		return err
	}
	if f.Matches(*entry) {
		return nil
	}
	if s.serviceReplaced(ctx, *entry) || !f.sameDeployment(*entry) {
		write := f.Write()
		write.ExpectedGeneration = entry.Generation
		_, err := s.RegisterSource(ctx, f.ID, write, "file")
		return err
	}
	// Control keeps the execution generation, and with it every accepted
	// result, where the change allows that.
	c := v1.RegistryControl{ExpectedGeneration: entry.Generation}
	if entry.State != f.write.State {
		c.State = &f.write.State
	}
	if entry.Mode != f.write.Mode {
		c.Mode = &f.write.Mode
	}
	if entry.Priority != f.write.Priority {
		c.Priority = &f.write.Priority
	}
	if !sameSelector(entry.Selector, f.selector) {
		if c.Selector = f.selector; c.Selector == nil {
			c.Selector = &v1.Selector{}
		}
	}
	if !sameLearning(entry.Learning, f.learning) {
		if c.Learning = f.learning; c.Learning == nil {
			c.Learning = &v1.LearningConfig{}
		}
	}
	return s.control(ctx, f.ID, c, "file")
}

// serviceReplaced confirms a mismatch that the last health check recorded,
// because registering an unchanged service again would discard its results.
func (s *Store) serviceReplaced(ctx context.Context, e Entry) bool {
	if e.LastError != "service_identity_mismatch" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer cancel()
	now, err := s.transport.Status(ctx, e.Endpoint, e.AuthEnv)
	return err != nil || now.Processor != e.Manifest.Processor || now.Contract != e.Manifest.Contract
}

func (s *Store) removeFilePlugin(ctx context.Context, e Entry) error {
	if s.publicationRequired(e.ID) {
		return ErrPublicationRequired
	}
	return s.Remove(ctx, e.ID, e.Generation)
}

func (s *Store) publicationRequired(id string) bool {
	return s.publication.RequiredProcessor != "" && s.publication.RequiredProcessor == id
}
