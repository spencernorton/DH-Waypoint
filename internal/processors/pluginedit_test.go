package processors

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
	"github.com/xeipuuv/gojsonschema"
)

func parsedFile(t *testing.T, body string) scannedPlugin {
	t.Helper()
	spec, err := parsePluginFile("sample.plugin.yml", []byte(body))
	require.NoError(t, err)
	return scannedPlugin{id: spec.ID, name: "sample.plugin.yml", data: []byte(body), spec: spec}
}

func ptr[T any](v T) *T { return &v }

func TestEditPluginFileKeepsWhatItDoesNotChange(t *testing.T) {
	raw, err := os.ReadFile("../../plugins/regex-classifier.plugin.yml")
	require.NoError(t, err)
	f := parsedFile(t, string(raw))

	var cfg regexWeightsConfig
	require.NoError(t, json.Unmarshal(f.spec.Write().Configuration, &cfg))
	cfg.Rules = append(cfg.Rules[1:], regexWeightRule{ID: "new", Pattern: `(?i)\bnew\b`, AddTags: []string{"yes"}})
	cfg.Rules[0].ContentType = "tv_show"
	configuration, err := json.Marshal(cfg)
	require.NoError(t, err)

	changed, err := editPluginFile(f, v1.PluginControl{
		Enabled: ptr(true), Mode: ptr("shadow"), Priority: ptr(30), Configuration: configuration,
		Selector: &v1.Selector{ContentTypes: []string{"unknown"}, SampleBasisPoints: ptr(5000)},
	})
	require.NoError(t, err)
	out := string(changed.data)
	for _, kept := range []string{
		"# Regex classifier: labels and tags torrents",
		"# shadow records what it would do without changing the catalogue",
		"# lower runs first",
		`pattern: "(?i)\\.flac$"`,
		"add_tags: [lossless]",
	} {
		require.Contains(t, out, kept)
	}
	require.NotContains(t, out, "tv-episode")
	require.Contains(t, out, "enabled: true")
	w := changed.spec.Write()
	require.True(t, changed.spec.Enabled)
	require.Equal(t, "shadow", w.Mode)
	require.Equal(t, 30, w.Priority)
	require.JSONEq(t, string(configuration), string(w.Configuration))
	require.Equal(t, 5000, *w.Selector.SampleBasisPoints)

	// An emptied filter leaves the file.
	again, err := editPluginFile(changed, v1.PluginControl{Selector: &v1.Selector{}})
	require.NoError(t, err)
	require.NotContains(t, string(again.data), "selector:")
}

func TestEditPluginFileRefuses(t *testing.T) {
	f := parsedFile(t, "driver: builtin/filter-list\nconfiguration: {reason: a}\n")
	_, err := editPluginFile(f, v1.PluginControl{Mode: ptr("yolo")})
	require.ErrorIs(t, err, ErrControl)
	_, err = editPluginFile(f, v1.PluginControl{Priority: ptr(5000)})
	require.ErrorIs(t, err, ErrControl)

	// Changing the anchor would change the selector too.
	shared := parsedFile(t, "driver: builtin/filter-list\nselector: {required_tags: &t [a]}\nconfiguration: {tag_only: true, tags: *t}\n")
	_, err = editPluginFile(shared, v1.PluginControl{Selector: &v1.Selector{RequiredTags: []string{"b"}}})
	require.ErrorIs(t, err, ErrRegistration)
	two := parsedFile(t, "driver: builtin/filter-list\n---\nsecond: document\n")
	_, err = editPluginFile(two, v1.PluginControl{Priority: ptr(5)})
	require.ErrorIs(t, err, ErrRegistration)
}

func TestReplacePluginFile(t *testing.T) {
	dir := t.TempDir()
	path := writePluginFile(t, dir, "a.plugin.yml", "one")
	require.NoError(t, os.Chmod(path, 0o640))
	require.ErrorIs(t, replacePluginFile(path, []byte("other"), []byte("two")), ErrRevision)
	require.NoError(t, replacePluginFile(path, []byte("one"), []byte("two")))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "two", string(got))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, left, 1, "no temporary file stays behind")

	link := filepath.Join(dir, "b.plugin.yml")
	require.NoError(t, os.Symlink(path, link))
	require.ErrorIs(t, replacePluginFile(link, []byte("two"), []byte("three")), ErrFolderReadOnly)

	if os.Geteuid() != 0 {
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		require.ErrorIs(t, replacePluginFile(path, []byte("two"), []byte("three")), ErrFolderReadOnly)
	}
}

// A form built from a schema must offer exactly the settings the driver reads.
func TestBuiltinSchemasDescribeTheirConfiguration(t *testing.T) {
	type schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	fields := func(v any) (out []string) {
		for f := range reflect.TypeOf(v).Fields() {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			out = append(out, name)
		}
		return out
	}
	names := func(raw json.RawMessage) (out []string) {
		var s schema
		require.NoError(t, json.Unmarshal(raw, &s))
		for name := range s.Properties {
			out = append(out, name)
		}
		return out
	}
	require.ElementsMatch(t, fields(filterListConfig{}), names(builtinSchemas[v1.DriverBuiltinFilter]))
	require.ElementsMatch(t, fields(trackerLivenessConfig{}), names(builtinSchemas[v1.DriverBuiltinLiveness]))
	regex := builtinSchemas[v1.DriverBuiltinRegex]
	require.ElementsMatch(t, fields(regexWeightsConfig{}), names(regex))
	var parts struct {
		Properties struct {
			Rules struct {
				Items json.RawMessage `json:"items"`
			} `json:"rules"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(regex, &parts))
	require.ElementsMatch(t, fields(regexWeightRule{}), names(parts.Properties.Rules.Items))
	require.Len(t, builtinSchemas, len(v1.Drivers)-1)

	f, err := ParsePluginFile("../../plugins/regex-classifier.plugin.yml")
	require.NoError(t, err)
	checked, err := gojsonschema.Validate(gojsonschema.NewBytesLoader(regex), gojsonschema.NewBytesLoader(f.Write().Configuration))
	require.NoError(t, err)
	require.True(t, checked.Valid(), "%v", checked.Errors())
}
