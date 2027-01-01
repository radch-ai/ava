package apitypes

// MemoryMode is the memory deployment selector.
type MemoryMode string

const (
	MemoryModeOff      MemoryMode = "off"      // default; no memory work
	MemoryModeExternal MemoryMode = "external" // Hindsight Cloud or user-managed server
	MemoryModeLocal    MemoryMode = "local"    // ava-supervised local Hindsight runtime
)

// MemoryExternal is the saved External HTTP setup as GET /api/memory
// returns it. The API key is vault-sealed: APIKeySet says one is
// stored, the value never echoes.
type MemoryExternal struct {
	BaseURL   string `json:"baseUrl,omitempty"`
	APIKeySet bool   `json:"apiKeySet"`
}

// MemoryLocal is the saved Local runtime setup as GET /api/memory
// returns it. Model is the extraction/reflect LLM for ava-managed
// local runtimes. AvaProvisioned marks a runtime ava itself installed
// (update operations are offered for it).
type MemoryLocal struct {
	RuntimePath      string      `json:"runtimePath,omitempty"`
	InstallIfMissing bool        `json:"installIfMissing"`
	AvaProvisioned   bool        `json:"avaProvisioned"`
	Model            *ModelEntry `json:"model,omitempty"`
}

// MemoryConfig is the saved memory configuration as GET /api/memory
// returns it: the active mode's setup, with the other mode's object
// zero-valued. Switching mode clears the leaving mode's fields.
type MemoryConfig struct {
	Mode     MemoryMode     `json:"mode"`
	External MemoryExternal `json:"external"`
	Local    MemoryLocal    `json:"local"`
}

// GetMemoryResponse is GET /api/memory's body: saved config (mode
// "off" and zero-valued objects before first save), the server-computed
// default local runtime path that prefills the path input, and whether
// this server can run the local runtime at all (Linux only).
type GetMemoryResponse struct {
	Config             MemoryConfig `json:"config"`
	DefaultRuntimePath string       `json:"defaultRuntimePath"`
	LocalSupported     bool         `json:"localSupported"`
}

// PutMemoryExternal is the External HTTP setup a draft carries. APIKey
// is write-only: empty keeps the stored key.
type PutMemoryExternal struct {
	BaseURL string `json:"baseUrl,omitempty"`
	APIKey  string `json:"apiKey,omitempty"`
}

// PutMemoryLocal is the Local runtime setup a draft carries.
type PutMemoryLocal struct {
	RuntimePath      string      `json:"runtimePath,omitempty"`
	InstallIfMissing bool        `json:"installIfMissing"`
	Model            *ModelEntry `json:"model,omitempty"`
}

// PutMemoryRequest is PUT /api/memory's body (Save) and POST
// /api/memory/test's body (draft test). Only the object of the
// requested mode is read; the other one is ignored. APIKey is
// write-only: empty keeps the stored key. An enabled mode is
// connection-tested server-side before anything persists; mode "off"
// saves without a connection.
type PutMemoryRequest struct {
	Mode     MemoryMode        `json:"mode"`
	External PutMemoryExternal `json:"external"`
	Local    PutMemoryLocal    `json:"local"`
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
