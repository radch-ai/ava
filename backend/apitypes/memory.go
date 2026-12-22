package apitypes

// MemoryMode is the memory deployment selector.
type MemoryMode string

const (
	MemoryModeOff      MemoryMode = "off"      // default; no memory work
	MemoryModeExternal MemoryMode = "external" // Hindsight Cloud or user-managed server
	MemoryModeLocal    MemoryMode = "local"    // ava-supervised local Hindsight runtime
)

// MemoryConfig is the saved memory configuration as GET /api/memory
// returns it. The external API key is vault-sealed: APIKeySet says one
// is stored, the value never echoes. Model is the extraction/reflect
// LLM for ava-managed local runtimes only; external deployments keep
// their model configuration server-side. AvaProvisioned marks a local
// runtime ava itself installed (update operations are offered for it).
type MemoryConfig struct {
	Mode             MemoryMode  `json:"mode"`
	BaseURL          string      `json:"baseUrl,omitempty"`
	APIKeySet        bool        `json:"apiKeySet"`
	RuntimePath      string      `json:"runtimePath,omitempty"`
	InstallIfMissing bool        `json:"installIfMissing"`
	AvaProvisioned   bool        `json:"avaProvisioned"`
	Model            *ModelEntry `json:"model,omitempty"`
}

// GetMemoryResponse is GET /api/memory's body: saved config (mode
// "off", empty fields before first save), the server-computed default
// local runtime path that prefills the path input, and whether this
// server can run the local runtime at all (Linux only).
type GetMemoryResponse struct {
	Config             MemoryConfig `json:"config"`
	DefaultRuntimePath string       `json:"defaultRuntimePath"`
	LocalSupported     bool         `json:"localSupported"`
}

// PutMemoryRequest is PUT /api/memory's body (Save) and POST
// /api/memory/test's body (draft test). APIKey is write-only: empty
// keeps the stored key. An enabled mode is connection-tested
// server-side before anything persists; mode "off" saves without a
// connection.
type PutMemoryRequest struct {
	Mode             MemoryMode  `json:"mode"`
	BaseURL          string      `json:"baseUrl,omitempty"`
	APIKey           string      `json:"apiKey,omitempty"`
	RuntimePath      string      `json:"runtimePath,omitempty"`
	InstallIfMissing bool        `json:"installIfMissing"`
	Model            *ModelEntry `json:"model,omitempty"`
}

// MemoryTestResult is POST /api/memory/test's response: the observed
// service/runtime version on success, or the actual failure.
type MemoryTestResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// MemoryUpdateCheckResponse is POST /api/memory/updates/check's body:
// checks the SAVED ava-provisioned installation, never unsaved edits;
// checking does not upgrade. ReleaseURL is the official release page
// for LatestVersion, set only when an update is available.
type MemoryUpdateCheckResponse struct {
	UpdateAvailable bool   `json:"updateAvailable"`
	CurrentVersion  string `json:"currentVersion,omitempty"`
	LatestVersion   string `json:"latestVersion,omitempty"`
	ReleaseURL      string `json:"releaseUrl,omitempty"`
	Message         string `json:"message,omitempty"`
}

// MemoryUpdateResponse is POST /api/memory/updates/apply's body: the
// explicit upgrade of an ava-provisioned installation plus its
// post-update connection test.
type MemoryUpdateResponse struct {
	Result  MemoryTestResult `json:"result"`
	Version string           `json:"version,omitempty"`
}
