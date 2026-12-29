package processors

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

func operatorAPI(t *testing.T, s *Store) func(method, path string, body any, into any) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	s.cfg.AdminToken = "synthetic-operator-token-0123456789"
	engine := gin.New()
	require.NoError(t, s.Apply(engine))
	return func(method, path string, body any, into any) int {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		r := httptest.NewRequest(method, "/api/processors/v1"+path, bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+string(s.cfg.AdminToken))
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		if into != nil {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), into), w.Body.String())
		}
		return w.Code
	}
}

func registered(t *testing.T, s *Store, id string) *Entry {
	t.Helper()
	all, err := s.Entries(testContext)
	require.NoError(t, err)
	return findEntry(all, id)
}

type apiProblem struct{ Error, Detail string }

func TestOperatorControlsPluginFiles(t *testing.T) {
	s, _, _ := fixture(t)
	call := operatorAPI(t, s)
	dir := t.TempDir()
	s.cfg.PluginsDir = dir
	path := writePluginFile(t, dir, "names.plugin.yml", `# Blocks by name.
enabled: false
driver: builtin/filter-list
mode: shadow # watch first
configuration:
  block_patterns: ["(?i)\\bcam\\b"] # recordings
`)
	writePluginFile(t, dir, "broken.plugin.yml", "driver: builtin/filter-list\nprioritty: 5\n")

	var folder v1.PluginFolder
	require.Equal(t, 200, call(http.MethodGet, "/plugins", nil, &folder))
	require.Equal(t, v1.PluginFilesContract, folder.Contract)
	require.True(t, folder.Enabled)
	require.True(t, folder.Writable)
	require.Equal(t, dir, folder.Directory)
	require.Len(t, folder.Plugins, 2)
	require.Equal(t, v1.PluginInvalid, folder.Plugins[0].Sync)
	require.Contains(t, folder.Plugins[0].Error, "prioritty")
	require.NotContains(t, folder.Plugins[0].Error, dir)
	require.Nil(t, folder.Plugins[0].PluginSettings)
	names := folder.Plugins[1]
	require.Equal(t, v1.PluginDisabled, names.Sync)
	require.False(t, names.Registered)
	require.Contains(t, string(names.ConfigurationSchema), "block_patterns")

	// Switching it on registers it at once and keeps the comments.
	var on v1.PluginFile
	require.Equal(t, 200, call(http.MethodPatch, "/plugins/names", v1.PluginControl{ExpectedRevision: names.Revision, Enabled: ptr(true)}, &on))
	require.Equal(t, v1.PluginInSync, on.Sync)
	require.True(t, on.Registered)
	entry := registered(t, s, "names")
	require.Equal(t, "file", entry.Source)
	require.Equal(t, entry.Generation, on.Generation)
	require.ErrorContains(t, s.SyncPluginDir(testContext), "prioritty")
	require.Equal(t, entry.Generation, registered(t, s, "names").Generation, "sync has nothing left to do")

	var problem apiProblem
	require.Equal(t, 409, call(http.MethodPatch, "/plugins/names", v1.PluginControl{ExpectedRevision: names.Revision, Mode: ptr("apply")}, &problem))
	require.Equal(t, "revision_conflict", problem.Error)

	// Settings that the plugin refuses change neither the file nor the registry.
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(before), "# recordings")
	require.Equal(t, 422, call(http.MethodPatch, "/plugins/names", v1.PluginControl{ExpectedRevision: on.Revision, Configuration: json.RawMessage(`{"block_patterns":["("]}`)}, &problem))
	require.Equal(t, apiProblem{"registration_rejected", "invalid_regex"}, problem)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(before), string(after))
	require.Equal(t, entry.Generation, registered(t, s, "names").Generation)
	require.Equal(t, 400, call(http.MethodPatch, "/plugins/names", map[string]any{"expected_revision": on.Revision, "configuration": nil}, &problem))
	require.Equal(t, 404, call(http.MethodPatch, "/plugins/absent", v1.PluginControl{Mode: ptr("apply")}, &problem))

	// The registry route leaves a plugin that a file defines alone.
	require.Equal(t, 409, call(http.MethodPatch, "/registry/names", v1.RegistryControl{ExpectedGeneration: entry.Generation, Mode: ptr("apply")}, &problem))
	require.Equal(t, "managed_by_file", problem.Error)
	require.Equal(t, 409, call(http.MethodPatch, "/registry/names", v1.RegistryControl{ExpectedGeneration: entry.Generation, Configuration: json.RawMessage(`{}`)}, &problem))
	require.Equal(t, "managed_by_file", problem.Error)

	if os.Geteuid() != 0 {
		require.NoError(t, os.Chmod(dir, 0o500))
		require.Equal(t, 200, call(http.MethodGet, "/plugins", nil, &folder))
		require.False(t, folder.Writable)
		require.Equal(t, 409, call(http.MethodPatch, "/plugins/names", v1.PluginControl{ExpectedRevision: on.Revision, Mode: ptr("apply")}, &problem))
		require.Equal(t, "plugin_folder_read_only", problem.Error)
		require.NoError(t, os.Chmod(dir, 0o700))
	}

	var off v1.PluginFile
	require.Equal(t, 200, call(http.MethodPatch, "/plugins/names", v1.PluginControl{ExpectedRevision: on.Revision, Enabled: ptr(false)}, &off))
	require.Equal(t, v1.PluginDisabled, off.Sync)
	require.Nil(t, registered(t, s, "names"))

	// Rescan answers with the folder even when a file is broken.
	require.Equal(t, 200, call(http.MethodPost, "/plugins/sync", nil, &folder))
	require.Len(t, folder.Plugins, 2)
}

func TestPluginFileOfAnUnreachableService(t *testing.T) {
	s, _, _ := fixture(t)
	call := operatorAPI(t, s)
	s.cfg.PluginsDir = t.TempDir()
	writePluginFile(t, s.cfg.PluginsDir, "remote.plugin.yml", "endpoint: http://127.0.0.1:1\nconfiguration: {}\n")

	var folder v1.PluginFolder
	require.Equal(t, 200, call(http.MethodPost, "/plugins/sync", nil, &folder))
	require.Equal(t, v1.PluginFailed, folder.Plugins[0].Sync)
	require.Equal(t, "service_unavailable", folder.Plugins[0].SyncError)
	var problem apiProblem
	require.Equal(t, 422, call(http.MethodPatch, "/plugins/remote", v1.PluginControl{ExpectedRevision: folder.Plugins[0].Revision, Mode: ptr("apply")}, &problem))
	require.Equal(t, "service_unavailable", problem.Detail)
	require.Equal(t, 200, call(http.MethodGet, "/plugins", nil, &folder))
	require.Equal(t, "shadow", folder.Plugins[0].Mode)

	// It can still be switched off: nothing is running. Other settings still
	// need the service's approval.
	require.Equal(t, 422, call(http.MethodPatch, "/plugins/remote", v1.PluginControl{ExpectedRevision: folder.Plugins[0].Revision, State: ptr("paused"), Configuration: json.RawMessage(`{"a":1}`)}, &problem))
	var off v1.PluginFile
	require.Equal(t, 200, call(http.MethodPatch, "/plugins/remote", v1.PluginControl{ExpectedRevision: folder.Plugins[0].Revision, State: ptr("paused")}, &off))
	require.Equal(t, "paused", off.State)
	require.Equal(t, v1.PluginFailed, off.Sync)
}

func TestPluginSyncNeverRemovesByAccident(t *testing.T) {
	s, _, _ := fixture(t)
	s.cfg.PluginsDir = t.TempDir()
	write := func(name, body string) string { return writePluginFile(t, s.cfg.PluginsDir, name, body) }
	write("one.plugin.yml", "id: uno\ndriver: builtin/filter-list\n")
	required := write("required.plugin.yml", "driver: builtin/filter-list\nmode: apply\n")
	claimed := write("claimed.plugin.yml", "driver: builtin/filter-list\n")
	require.NoError(t, s.SyncPluginDir(testContext))
	uno, needed := registered(t, s, "uno"), registered(t, s, "required")
	require.NotNil(t, uno)

	// A folder that is not there, as after a failed mount.
	dir := s.cfg.PluginsDir
	s.cfg.PluginsDir = filepath.Join(dir, "gone")
	require.NoError(t, s.SyncPluginDir(testContext))
	require.Equal(t, uno.Generation, registered(t, s, "uno").Generation)
	s.cfg.PluginsDir = dir

	// A typo in a file whose name differs from its ID.
	write("one.plugin.yml", "id: uno\ndriver: builtin/filter-list\nmode: yolo\n")
	require.Error(t, s.SyncPluginDir(testContext))
	require.Equal(t, uno.Generation, registered(t, s, "uno").Generation)

	// An editor that empties the file before it writes, or a key in quotes.
	for _, body := range []string{"", "'id': uno\ndriver: [\n"} {
		write("one.plugin.yml", body)
		require.Error(t, s.SyncPluginDir(testContext))
		require.Equal(t, uno.Generation, registered(t, s, "uno").Generation)
	}
	// Two files with one ID: neither is applied, whatever they are called.
	write("one.plugin.yml", "id: uno\ndriver: builtin/filter-list\n")
	write("another.plugin.yml", "id: uno\nenabled: false\ndriver: builtin/filter-list\n")
	require.ErrorContains(t, s.SyncPluginDir(testContext), "duplicate plugin id")
	require.Equal(t, uno.Generation, registered(t, s, "uno").Generation)
	require.NoError(t, os.Remove(filepath.Join(dir, "another.plugin.yml")))
	require.NoError(t, s.SyncPluginDir(testContext))
	require.Equal(t, uno.Generation, registered(t, s, "uno").Generation)

	// The processor that the serving policy requires.
	s.publication = serving.Config{RequiredProcessor: "required"}
	require.NoError(t, os.Remove(required))
	require.ErrorIs(t, s.SyncPluginDir(testContext), ErrPublicationRequired)
	require.Equal(t, needed.Generation, registered(t, s, "required").Generation)
	write("required.plugin.yml", "enabled: false\ndriver: builtin/filter-list\nmode: apply\n")
	require.ErrorIs(t, s.SyncPluginDir(testContext), ErrPublicationRequired)
	folder, err := s.PluginFolder(testContext)
	require.NoError(t, err)
	require.Equal(t, v1.PluginFailed, folder.Plugins[2].Sync)
	require.Equal(t, "publication_processor_required", folder.Plugins[2].SyncError)
	write("required.plugin.yml", "driver: builtin/filter-list\nmode: apply\n")

	// A registration that the API took over belongs to the API.
	entry := registered(t, s, "claimed")
	_, err = s.Register(testContext, "claimed", v1.RegistryWrite{
		ExpectedGeneration: entry.Generation, Driver: v1.DriverBuiltinFilter, Mode: "shadow", State: "active", Priority: 3, Configuration: json.RawMessage(`{}`),
	})
	require.NoError(t, err)
	_ = s.SyncPluginDir(testContext)
	require.Equal(t, 3, registered(t, s, "claimed").Priority)
	folder, err = s.PluginFolder(testContext)
	require.NoError(t, err)
	require.Equal(t, v1.PluginConflict, folder.Plugins[0].Sync)
	require.NoError(t, os.Remove(claimed))
	_ = s.SyncPluginDir(testContext)
	require.Equal(t, "api", registered(t, s, "claimed").Source)

	// enabled: false removes a file-managed plugin.
	write("one.plugin.yml", "id: uno\nenabled: false\ndriver: builtin/filter-list\n")
	require.NoError(t, s.SyncPluginDir(testContext))
	require.Nil(t, registered(t, s, "uno"))
}

func TestPluginFolderAnswerHoldsNoSecretsOrPaths(t *testing.T) {
	s, _, _ := fixture(t)
	dir := t.TempDir()
	s.cfg.PluginsDir = dir + "/"
	writePluginFile(t, dir, "leaky.plugin.yml", "driver: builtin/filter-list\nconfiguration: {token: synthetic-value}\n")
	writePluginFile(t, dir, "wrong.plugin.yml", "driver: builtin/filter-list\nmode: yolo\n")
	folder, err := s.PluginFolder(testContext)
	require.NoError(t, err)
	raw, err := json.Marshal(folder.Plugins)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "synthetic-value")
	require.NotContains(t, string(raw), dir)
	require.Contains(t, folder.Plugins[0].Error, "must not contain credentials")
}

// A service that answered with another identity for a moment, and is itself
// again when the file is edited, keeps its results.
func TestPluginFileEditAfterARecoveredMismatch(t *testing.T) {
	s, pool, _ := fixture(t)
	s.cfg.PluginsDir = t.TempDir()
	svc := newService(t, "remote", []v1.Stage{v1.Classify}, nil)
	body := "endpoint: " + svc.server.URL + "\nmode: apply\nconfiguration: {}\n"
	writePluginFile(t, s.cfg.PluginsDir, "remote.plugin.yml", body)
	require.NoError(t, s.SyncPluginDir(testContext))
	before := registered(t, s, "remote")
	_, err := pool.Exec(testContext, `UPDATE processor_registry SET last_error='service_identity_mismatch'`)
	require.NoError(t, err)
	writePluginFile(t, s.cfg.PluginsDir, "remote.plugin.yml", body+"priority: 3\n")
	require.NoError(t, s.SyncPluginDir(testContext))
	after := registered(t, s, "remote")
	require.Equal(t, 3, after.Priority)
	require.Equal(t, before.ExecutionGeneration, after.ExecutionGeneration)
}

// Results stay valid when a file changes only the order or drains the plugin.
func TestPluginFileEditKeepsExecutionGeneration(t *testing.T) {
	s, _, _ := fixture(t)
	s.cfg.PluginsDir = t.TempDir()
	body := "driver: builtin/filter-list\nconfiguration: {reason: a}\n"
	writePluginFile(t, s.cfg.PluginsDir, "a.plugin.yml", body)
	require.NoError(t, s.SyncPluginDir(testContext))
	first := registered(t, s, "a")

	writePluginFile(t, s.cfg.PluginsDir, "a.plugin.yml", body+"priority: 4\nstate: draining\n")
	require.NoError(t, s.SyncPluginDir(testContext))
	second := registered(t, s, "a")
	require.Equal(t, 4, second.Priority)
	require.Equal(t, "draining", second.State)
	require.Equal(t, first.ExecutionGeneration, second.ExecutionGeneration)

	writePluginFile(t, s.cfg.PluginsDir, "a.plugin.yml", body+"learning: {enabled: false, mode: log_only}\nselector: {excluded: false}\n")
	require.NoError(t, s.SyncPluginDir(testContext))
	third := registered(t, s, "a")
	require.Greater(t, third.ExecutionGeneration, second.ExecutionGeneration, "another filter needs new results")
	require.False(t, *third.Selector.Excluded)
	require.NoError(t, s.SyncPluginDir(testContext))
	require.Equal(t, third.Generation, registered(t, s, "a").Generation, "a switched-off learning section is no difference")

	writePluginFile(t, s.cfg.PluginsDir, "a.plugin.yml", body)
	require.NoError(t, s.SyncPluginDir(testContext))
	require.True(t, registered(t, s, "a").Selector.IsEmpty())
}

func TestReorderPlugins(t *testing.T) {
	s, _, _ := fixture(t)
	call := operatorAPI(t, s)
	s.cfg.PluginsDir = t.TempDir()
	path := writePluginFile(t, s.cfg.PluginsDir, "file.plugin.yml", "# keep me\ndriver: builtin/filter-list\npriority: 50\n")
	require.NoError(t, s.SyncPluginDir(testContext))
	for id, priority := range map[string]int{"first": 10, "last": 90} {
		_, err := s.Register(testContext, id, v1.RegistryWrite{Driver: v1.DriverBuiltinFilter, Mode: "apply", State: "active", Priority: priority, Configuration: json.RawMessage(`{}`)})
		require.NoError(t, err)
	}
	generations := func() map[string]int64 {
		out := map[string]int64{}
		for _, id := range []string{"first", "file", "last"} {
			out[id] = registered(t, s, id).Generation
		}
		return out
	}
	before := map[string]*Entry{"first": registered(t, s, "first"), "file": registered(t, s, "file"), "last": registered(t, s, "last")}

	var order v1.Order
	require.Equal(t, 200, call(http.MethodPut, "/order", v1.OrderWrite{Order: []string{"file", "first", "last"}, ExpectedGenerations: generations()}, &order))
	require.Equal(t, v1.OrderContract, order.Contract)
	require.Equal(t, v1.OrderEntry{ID: "last", Priority: 90, Generation: before["last"].Generation}, order.Processors[2], "a plugin that keeps its place is not touched")
	require.Equal(t, 10, order.Processors[0].Priority)
	require.Equal(t, 50, order.Processors[1].Priority)
	for id, entry := range before {
		require.Equal(t, entry.ExecutionGeneration, registered(t, s, id).ExecutionGeneration)
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "# keep me\ndriver: builtin/filter-list\npriority: 10\n", string(raw))
	now := generations()
	require.Equal(t, now["file"], order.Processors[0].Generation)
	require.NoError(t, s.SyncPluginDir(testContext))
	require.Equal(t, now, generations(), "the file already says the same")

	var problem apiProblem
	stale := v1.OrderWrite{Order: []string{"first", "file", "last"}, ExpectedGenerations: map[string]int64{"first": before["first"].Generation, "file": now["file"], "last": now["last"]}}
	require.Equal(t, 409, call(http.MethodPut, "/order", stale, &problem))
	require.Equal(t, "generation_conflict", problem.Error)
	require.Equal(t, 409, call(http.MethodPut, "/order", v1.OrderWrite{Order: []string{"first", "last"}, ExpectedGenerations: map[string]int64{"first": now["first"], "last": now["last"]}}, &problem))
	require.Equal(t, 400, call(http.MethodPut, "/order", v1.OrderWrite{Order: []string{"first", "first", "last"}, ExpectedGenerations: now}, &problem))

	// Equal priorities cannot express an order, so they are spread out.
	require.NoError(t, s.Control(testContext, "last", v1.RegistryControl{ExpectedGeneration: now["last"], Priority: ptr(50)}))
	require.Equal(t, 200, call(http.MethodPut, "/order", v1.OrderWrite{Order: []string{"last", "first", "file"}, ExpectedGenerations: generations()}, &order))
	for i, want := range []string{"last", "first", "file"} {
		require.Equal(t, want, order.Processors[i].ID)
		require.Equal(t, (i+1)*10, order.Processors[i].Priority)
	}

	// A file that cannot be written leaves everything as it was.
	if os.Geteuid() != 0 {
		require.NoError(t, os.Chmod(s.cfg.PluginsDir, 0o500))
		now = generations()
		require.Equal(t, 409, call(http.MethodPut, "/order", v1.OrderWrite{Order: []string{"file", "first", "last"}, ExpectedGenerations: now}, &problem))
		require.Equal(t, "plugin_folder_read_only", problem.Error)
		require.NoError(t, os.Chmod(s.cfg.PluginsDir, 0o700))
		require.Equal(t, now, generations())
	}
}

func TestRegistryConfigurationControl(t *testing.T) {
	s, _, _ := fixture(t)
	call := operatorAPI(t, s)
	svc := newService(t, "remote", []v1.Stage{v1.Classify}, nil)
	entry, err := s.Register(testContext, "remote", v1.RegistryWrite{
		Endpoint: svc.server.URL, Mode: "apply", State: "active", Priority: 40, Selector: &v1.Selector{ContentTypes: []string{"unknown"}}, Configuration: json.RawMessage(`{}`),
	})
	require.NoError(t, err)
	s.publication = serving.Config{RequiredProcessor: "remote"}

	var status v1.ProcessorStatus
	require.Equal(t, 200, call(http.MethodGet, "/registry/remote", nil, &status))
	require.Equal(t, "api", status.Source)
	require.True(t, status.PublicationRequired)
	require.NotEmpty(t, status.ConfigurationSchema)

	// The same configuration is no change, so nothing is invalidated.
	require.Equal(t, 200, call(http.MethodPatch, "/registry/remote", v1.RegistryControl{ExpectedGeneration: entry.Generation, Configuration: json.RawMessage(`{}`)}, &status))
	require.Equal(t, entry.Generation, status.Generation)

	filter, err := s.Register(testContext, "names", v1.RegistryWrite{Driver: v1.DriverBuiltinFilter, Mode: "shadow", State: "active", Priority: 5, Selector: &v1.Selector{ContentTypes: []string{"movie"}}, Configuration: json.RawMessage(`{"reason":"a"}`)})
	require.NoError(t, err)
	require.Equal(t, 200, call(http.MethodPatch, "/registry/names", v1.RegistryControl{ExpectedGeneration: filter.Generation, Mode: ptr("apply"), Configuration: json.RawMessage(`{"blocked_extensions":["exe"]}`)}, &status))
	require.JSONEq(t, `{"blocked_extensions":["exe"]}`, string(status.Configuration))
	require.Equal(t, "apply", status.Mode)
	require.Equal(t, 5, status.Priority)
	require.Equal(t, []string{"movie"}, status.Selector.ContentTypes)
	require.False(t, status.PublicationRequired)
	require.Contains(t, string(status.ConfigurationSchema), "blocked_extensions")

	var problem apiProblem
	require.Equal(t, 409, call(http.MethodPatch, "/registry/names", v1.RegistryControl{ExpectedGeneration: filter.Generation, Configuration: json.RawMessage(`{}`)}, &problem))
	require.Equal(t, 422, call(http.MethodPatch, "/registry/names", v1.RegistryControl{ExpectedGeneration: status.Generation, Configuration: json.RawMessage(`{"unknown":1}`)}, &problem))
	require.Equal(t, apiProblem{"registration_rejected", "invalid_configuration"}, problem)
	require.Equal(t, 400, call(http.MethodPatch, "/registry/names", map[string]any{"expected_generation": status.Generation, "configuration": []int{1}}, &problem))
	require.Equal(t, "invalid_control", problem.Error)
}
