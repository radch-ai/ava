package apitypes

// MCP server wire types. Secret VALUES never appear in any response:
// requests accept headers and env maps, responses list key names only.
// Two transports: "http" (streamable HTTP) and "stdio" (a local process
// ava spawns).

// McpServer is one configured MCP server as the API returns it:
// connection config plus diagnostics. HeaderKeys and EnvKeys are the
// sealed maps' key names, never their values. CatalogState is "active"
// or "paused" (a listing the catalog rejects as a whole pauses new
// calls). SkippedToolCount and SkippedTools name the tools the last
// listing left out. Transport is "http" or "stdio": only the fields of
// its own transport are populated.
type McpServer struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Transport  string   `json:"transport"` // "http" | "stdio"
	URL        string   `json:"url,omitempty"`
	Command    string   `json:"command,omitempty"`
	Args       []string `json:"args,omitempty"`
	HeaderKeys []string `json:"headerKeys,omitempty"`
	EnvKeys    []string `json:"envKeys,omitempty"`
	InheritEnv bool     `json:"inheritEnv,omitempty"`
	TimeoutMs  *int64   `json:"timeoutMs,omitempty"`
	Enabled    bool     `json:"enabled"`
	ToolCount  int64    `json:"toolCount"`
	// SkippedToolCount counts the tools the last listing read to the end
	// left out. SkippedTools holds the first 32 of them.
	SkippedToolCount int64            `json:"skippedToolCount"`
	SkippedTools     []McpSkippedTool `json:"skippedTools,omitempty"`
	CatalogState     string           `json:"catalogState"` // "active" | "paused"
	// AllowPrivateNetwork approves loopback/LAN destinations for this
	// endpoint; AllowPlaintext approves sending credentials to it over
	// plaintext HTTP.
	AllowPrivateNetwork bool `json:"allowPrivateNetwork"`
	AllowPlaintext      bool `json:"allowPlaintext"`
	// AuthMode names the owner of the connection's Authorization
	// header: "manual" (the sealed static headers) or "oauth" (the
	// managed grant a sign-in installed). It describes credential
	// ownership, never connection health.
	AuthMode  string  `json:"authMode"`
	LastError *string `json:"lastError,omitempty"`
	// Instructions is the scrubbed text the server sent in its initialize
	// reply, as stored; absent when the server publishes none.
	Instructions string `json:"instructions,omitempty"`
	// Catalog is the display metadata of the catalog entry this server
	// was installed from; absent for manual or legacy installs.
	Catalog *CatalogServerDetail `json:"catalog,omitempty"`
}

// McpDiscoveredTool is one tool a server reported, in create/refresh
// responses: the catalog id plus the metadata that was published.
type McpDiscoveredTool struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// McpSkippedTool is one tool a listing reported and the catalog left out.
type McpSkippedTool struct {
	Position int    `json:"position"`
	Name     string `json:"name"` // "" when it is empty or holds a credential
	Message  string `json:"message"`
}

// CreateMcpServerRequest is POST /api/mcp/servers' body. Headers and env
// are sealed on save and never echoed back. The two policy flags are
// absent means false: a fresh server has no destination or plaintext
// exception. Transport defaults to "http"; a stdio server requires
// Command and AcknowledgeProcessExecution, and rejects the http-only
// fields.
type CreateMcpServerRequest struct {
	Name string `json:"name"`
	// CatalogName is the canonical registry entry the install started
	// from; the backend resolves and stores its display snapshot.
	CatalogName         string            `json:"catalogName,omitempty"`
	Transport           string            `json:"transport,omitempty"` // "http" (default) | "stdio"
	URL                 string            `json:"url,omitempty"`
	Command             string            `json:"command,omitempty"`
	Args                []string          `json:"args,omitempty"`
	Headers             map[string]string `json:"headers,omitempty"`
	Env                 map[string]string `json:"env,omitempty"`
	InheritEnv          bool              `json:"inheritEnv,omitempty"`
	TimeoutMs           *int64            `json:"timeoutMs,omitempty"`
	AllowPrivateNetwork *bool             `json:"allowPrivateNetwork,omitempty"`
	AllowPlaintext      *bool             `json:"allowPlaintext,omitempty"`
	// AcknowledgeProcessExecution accepts that a stdio server runs a
	// process with the administrator's privileges.
	AcknowledgeProcessExecution bool `json:"acknowledgeProcessExecution,omitempty"`
}

// UpdateMcpServerRequest is PATCH /api/mcp/servers/{id}'s body with
// absent-keeps semantics. Nil maps and slices keep the stored values; a
// present map, slice, or pointer replaces what is stored wholesale —
// an explicit empty object clears the map. ClearTimeoutMs drops a stored
// timeout (pointer fields cannot express absent-vs-null). A URL change
// resets both policy flags unless the same patch re-approves them
// (a destination change invalidates its approval). A transport change is
// a connection edit; a changed command or args clears the process
// acknowledgment unless the same patch acknowledges again.
// On an oauth server, a destination, transport or Authorization-header
// edit is verified with static credentials alone and switches it to
// manual when that check succeeds; an explicit authMode="manual" is the
// same cutover without moving the connection; other edits keep the
// grant. A failed check leaves the grant and the stored configuration
// intact.
type UpdateMcpServerRequest struct {
	Name           *string           `json:"name,omitempty"`
	Transport      *string           `json:"transport,omitempty"`
	URL            *string           `json:"url,omitempty"`
	Command        *string           `json:"command,omitempty"`
	Args           []string          `json:"args,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	InheritEnv     *bool             `json:"inheritEnv,omitempty"`
	TimeoutMs      *int64            `json:"timeoutMs,omitempty"`
	ClearTimeoutMs bool              `json:"clearTimeoutMs,omitempty"`
	// AllowPrivateNetwork/AllowPlaintext: absent keeps, explicit false
	// clears, true approves.
	AllowPrivateNetwork *bool `json:"allowPrivateNetwork,omitempty"`
	AllowPlaintext      *bool `json:"allowPlaintext,omitempty"`
	// AcknowledgeProcessExecution is required when this patch changes a
	// stdio server's command or args.
	AcknowledgeProcessExecution bool `json:"acknowledgeProcessExecution,omitempty"`
	// Enabled is the global server switch -- a pure state flip: no
	// verify, no config write. Disabling closes the live client and
	// cancels its admitted calls; enabling reconnects best-effort
	// (degrade, never fail).
	Enabled *bool `json:"enabled,omitempty"`
	// AuthMode carries the explicit reverse cutover: "manual" hands the
	// Authorization header back to the patch's static credentials (or
	// none), verified without the managed token source, and removes the
	// managed grant in the same successful commit. Absence keeps the
	// current owner; "oauth" is rejected — activation is a sign-in.
	AuthMode *string `json:"authMode,omitempty"`
}

// McpServerWithToolsResponse is the body of every write that answers a
// server plus its listing: create, patch, and refresh. Every tool a
// discovery pass reports is published; the per-turn model-facing name is
// built from the server's stored prefix.
type McpServerWithToolsResponse struct {
	Server McpServer           `json:"server"`
	Tools  []McpDiscoveredTool `json:"tools"`
}

// GetMcpServerResponse is GET /api/mcp/servers/{id}'s body: one
// configured server plus its persisted catalog rows. The write
// responses keep their discovery-report shape; this read answers the
// persisted switches the detail page renders.
type GetMcpServerResponse struct {
	Server McpServer `json:"server"`
	Tools  []Tool    `json:"tools"`
}

// DeleteMcpServerResponse is DELETE /api/mcp/servers/{id}'s body.
type DeleteMcpServerResponse struct {
	Message string `json:"message"`
}

// McpToolDefinitionResponse is GET /api/mcp/servers/{id}/tools/{toolId}/
// definition's body: the stored, sanitized definition exactly as the
// server advertised it. Connection facts live in the server config,
// not here.
type McpToolDefinitionResponse struct {
	DefinitionJSON string `json:"definitionJson"`
}
