package v1

import "encoding/json"

const (
	PluginFilesContract = "dh-waypoint.processors.plugin-files.v1"
	OrderContract       = "dh-waypoint.processors.order.v1"
)

// What the last look at a plugin file led to.
const (
	PluginInSync   = "in_sync"  // the registration carries the file's settings
	PluginPending  = "pending"  // the next sync applies the file
	PluginDisabled = "disabled" // enabled: false, not registered
	PluginInvalid  = "invalid"  // the file cannot be read; see Error
	PluginFailed   = "failed"   // the file could not be applied; see SyncError
	PluginConflict = "conflict" // the operator API owns this ID with other settings
)

// PluginFolder answers GET /api/processors/v1/plugins and POST .../plugins/sync.
type PluginFolder struct {
	Contract   string `json:"contract"`
	ObservedAt string `json:"observed_at"`
	Directory  string `json:"directory"`
	// Enabled is false when no plugins directory is configured.
	Enabled bool `json:"enabled"`
	// Writable is false when the directory is mounted read-only: its files
	// are applied, but PATCH .../plugins/:id cannot change them.
	Writable            bool         `json:"writable"`
	Error               string       `json:"error"`
	SyncIntervalSeconds int          `json:"sync_interval_seconds"`
	Plugins             []PluginFile `json:"plugins"`
}

// PluginFile is one file of the plugins directory. The settings are absent
// when the file is invalid.
type PluginFile struct {
	ID       string `json:"id"`
	File     string `json:"file"`
	Revision string `json:"revision"` // SHA-256 of the file
	Valid    bool   `json:"valid"`
	Error    string `json:"error"`
	Sync     string `json:"sync"`
	*PluginSettings
}

type PluginSettings struct {
	Enabled             bool            `json:"enabled"`
	Driver              string          `json:"driver"`
	Endpoint            string          `json:"endpoint"`
	AuthEnv             string          `json:"auth_env"`
	Mode                string          `json:"mode"`
	State               string          `json:"state"`
	Priority            int             `json:"priority"`
	Selector            *Selector       `json:"selector"`
	Learning            *LearningConfig `json:"learning"`
	Configuration       json.RawMessage `json:"configuration"`
	ConfigurationSchema json.RawMessage `json:"configuration_schema"`
	Registered          bool            `json:"registered"`
	Generation          int64           `json:"generation"`
	SyncError           string          `json:"sync_error"`
}

// PluginControl changes only the supplied settings of a plugin file and
// applies the file at once. Configuration is a complete replacement.
type PluginControl struct {
	ExpectedRevision string          `json:"expected_revision"`
	Enabled          *bool           `json:"enabled,omitempty"`
	State            *string         `json:"state,omitempty"`
	Mode             *string         `json:"mode,omitempty"`
	Priority         *int            `json:"priority,omitempty"`
	Selector         *Selector       `json:"selector,omitempty"`
	Learning         *LearningConfig `json:"learning,omitempty"`
	Configuration    json.RawMessage `json:"configuration,omitempty"`
}

// OrderWrite names every registered processor once, first to last.
type OrderWrite struct {
	Order               []string         `json:"order"`
	ExpectedGenerations map[string]int64 `json:"expected_generations"`
}

type OrderEntry struct {
	ID         string `json:"id"`
	Priority   int    `json:"priority"`
	Generation int64  `json:"generation"`
}

type Order struct {
	Contract   string       `json:"contract"`
	Processors []OrderEntry `json:"processors"`
}
