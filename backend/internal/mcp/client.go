package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"

	"github.com/radch-ai/ava/backend/internal/security"
)

// errClientClosed refuses a dispatch on a connection that is already
// torn down: a live one is resolved from the manager, never resurrected.
var errClientClosed = errors.New("mcp server connection is closed")

// Client is one live MCP server connection.
type Client struct {
	id      string
	cfg     ServerConfig
	timeout time.Duration
	tr      transport.Interface
	cli     *client.Client
	cancel  context.CancelFunc
	// proc owns the spawned child for a stdio connection; nil over http.
	proc *stdioProc
	// mgr is the manager that installed this client (nil until Adopt):
	// tools resolve their live connection through it instead of pinning
	// the client they were listed on.
	mgr *Manager

	// calls counts borrowed dispatches so a replaced client is closed only
	// after the work already on its wire returns. closed refuses new
	// borrows once teardown has begun.
	callsMu sync.Mutex
	calls   int
	closed  bool
	drained chan struct{}

	// scrub redacts this server's known credential values plus the
	// pattern battery from everything model- or log-visible.
	scrub *security.Scrubber

	// instructions is the initialize reply's instructions text, scrubbed
	// at capture; "" when the server published none.
	instructions string

	// cache is the last committed generation's wrapped tools keyed by
	// remote name — the per-run lookup path, no network.
	mu    sync.Mutex
	cache map[string]tool.InvokableTool

	// syncMu serializes staged publication: one generation is staged,
	// published by the caller's write, then committed or discarded, so a
	// replacement implementation is never live under an older approved
	// definition.
	syncMu         sync.Mutex
	staged         map[string]tool.InvokableTool
	stagedListing  []ListedTool
	stagedSkipped  SkippedTools
	stagedComplete bool

	closeOnce sync.Once
	closeErr  error
}

// Dial builds the transport for cfg and starts a client without caching
// it: the caller owns the result until Manager.Adopt (or Close).
func Dial(ctx context.Context, cfg ServerConfig) (*Client, error) {
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("mcp server %s: %w", cfg.ID, &ConfigError{err})
	}
	// One scrubber per connection build: transport, protocol logging
	// and the client itself share it.
	scrub := security.NewScrubber(cfg.KnownSecrets())
	scrub.Watch(cfg.TokenSecrets)
	var (
		tr   transport.Interface
		proc *stdioProc
	)
	if cfg.Transport == TransportStdio {
		var err error
		if proc, tr, err = spawnStdio(cfg, scrub); err != nil {
			return nil, startupError(scrub, "start", err)
		}
	} else {
		var err error
		if tr, err = newTransport(cfg, scrub); err != nil {
			return nil, err
		}
	}
	return newClient(ctx, cfg, tr, proc, scrub)
}

// newTransport builds the streamable-HTTP transport over the hardened
// client: no proxy, no redirects, pinned dial, bounded body, scrubbed
// protocol logging. The scrubber is the caller's — one per connection
// build, shared by transport, logging and the invokables.
func newTransport(cfg ServerConfig, scrub *security.Scrubber) (transport.Interface, error) {
	opts := []transport.StreamableHTTPCOption{
		transport.WithHTTPBasicClient(newHTTPClient(cfg, scrub)),
		transport.WithHTTPLogger(scrubLogger{scrub: scrub, log: transportLog}),
	}
	if len(cfg.Headers) > 0 {
		opts = append(opts, transport.WithHTTPHeaders(cfg.Headers))
	}
	tr, err := transport.NewStreamableHTTP(cfg.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("streamable HTTP connection: %w", err)
	}
	return tr, nil
}

// newClient starts a client over an already-built transport and completes
// the MCP initialize handshake. The transport's lifetime context is
// manager-owned (not the caller's request context). proc is the spawned
// child for a stdio connection (nil over http).
func newClient(ctx context.Context, cfg ServerConfig, tr transport.Interface, proc *stdioProc, scrub *security.Scrubber) (*Client, error) {
	lifetime, cancel := context.WithCancel(context.Background())
	c := &Client{
		id:      cfg.ID,
		cfg:     cfg,
		timeout: cfg.timeout(),
		tr:      tr,
		cli:     client.NewClient(tr),
		cancel:  cancel,
		proc:    proc,
		scrub:   scrub,
	}
	if err := c.cli.Start(lifetime); err != nil {
		_ = c.teardown()
		return nil, c.wrapStartupError("start", err)
	}

	// The handshake is the only network-shaped step before use: bound it by
	// both the caller's deadline and the per-call timeout.
	initCtx, initCancel := context.WithTimeout(ctx, c.timeout)
	defer initCancel()
	if proc != nil {
		// A stdio child that dies mid-handshake leaves the pending
		// Initialize waiting for its deadline: mcp-go's reader returns
		// silently on stdout EOF. Cancel as soon as the reaper sees the
		// exit, so an instantly-crashing server answers the request.
		stopWatch := make(chan struct{})
		defer close(stopWatch)
		go func() {
			select {
			case <-proc.exited:
				initCancel()
			case <-stopWatch:
			}
		}()
	}
	result, err := c.cli.Initialize(initCtx, mcpsdk.InitializeRequest{
		Params: mcpsdk.InitializeParams{
			ProtocolVersion: mcpsdk.LATEST_PROTOCOL_VERSION,
			ClientInfo:      mcpsdk.Implementation{Name: "ava", Version: "dev"},
		},
	})
	if err != nil {
		_ = c.teardown()
		return nil, c.wrapStartupError("initialize", err)
	}
	// The instructions ride the handshake, so they are scrubbed once here
	// and stored with the listing; a scrubbing miss keeps the text.
	c.instructions, _ = c.scrub.ScrubString(result.Instructions)
	return c, nil
}

// Instructions is the scrubbed initialize reply's instructions — the
// server's own prompt text, "" when it published none.
func (c *Client) Instructions() string {
	return c.instructions
}

// wrapStartupError scrubs server-controlled startup text with this
// server's known values while keeping the host's own destination
// and credential denials identifiable: those carry no server text, so
// their error chains survive for errors.Is callers.
func (c *Client) wrapStartupError(stage string, err error) error {
	if errors.Is(err, ErrDestinationDenied) || errors.Is(err, ErrLinkLocalDenied) ||
		errors.Is(err, security.ErrReservedDenied) ||
		errors.Is(err, security.ErrUnspecifiedDenied) ||
		errors.Is(err, security.ErrUnresolved) ||
		errors.Is(err, ErrInsecureCredentials) {
		return fmt.Errorf("%s: %w", stage, err)
	}
	return startupError(c.scrub, stage, err)
}

// startupError renders one scrubbed startup stage failure: the text can
// carry server- or filesystem-controlled strings, never a secret. The
// host's own "executable not found" and "permission denied" spawn
// classes keep their sentinels so callers can tell a permanent failure
// from a transient one; the sentinels' text is static, so nothing
// unscrubbed joins the message.
func startupError(scrub *security.Scrubber, stage string, err error) error {
	detail, _ := scrub.ScrubString(err.Error())
	switch {
	case errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s: %s (%w)", stage, detail, exec.ErrNotFound)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%s: %s (%w)", stage, detail, fs.ErrPermission)
	}
	return fmt.Errorf("%s: %s", stage, detail)
}

// Catalog bounds: one discovery pass admits at most this many
// pages, tools and decoded catalog bytes. Exceeding any of them
// rejects the generation.
const (
	MaxCatalogPages = 50
	MaxCatalogTools = 1024
	MaxCatalogBytes = 2 << 20
)

// errRepeatedCursor marks a server that hands back the same cursor
// forever: a malformed listing, never a stream to keep reading.
var errRepeatedCursor = errors.New("listing repeated its pagination cursor")

// ListedTool is one of a server's tools after discovery: everything the
// catalog stores and every consumer needs — the identity, the
// sanitized definition, and the decoded input tree the runtime's
// adapter reuses (one decode per schema, shared by validation, the
// stored definition and the number-repair walk).
type ListedTool struct {
	Remote      string
	Description string
	// DefinitionJSON is the stored, sanitized definition the UI renders.
	DefinitionJSON string
	// input is the UseNumber-decoded input schema; in-package only.
	input any
}

// rawTool is one entry of a raw tools/list page: the schema and
// annotation bytes exactly as the server advertised them. mcp-go's typed
// Tool drops schema keywords it does not model ($ref, items, anyOf …), so
// the listing is parsed here — the stored definition must be the
// advertised one, not a lossy re-encoding.
type rawTool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
	Annotations  json.RawMessage `json:"annotations"`
}

// listingPage is one decoded tools/list response.
type listingPage struct {
	Tools      []rawTool `json:"tools"`
	NextCursor string    `json:"nextCursor"`
}

// listTools reads the server's complete listing under the catalog
// bounds: pages, tools and cumulative bytes are counted as they arrive,
// so an oversized catalog aborts before it is accumulated whole.
func (c *Client) listTools(ctx context.Context) ([]rawTool, error) {
	var (
		out    []rawTool
		cursor string
		bytes  int
		seen   = make(map[string]struct{})
	)
	for page := 1; ; page++ {
		if page > MaxCatalogPages {
			return nil, fmt.Errorf("%w: more than %d pages", errCatalogTooLarge, MaxCatalogPages)
		}
		res, err := c.listPage(ctx, cursor, page)
		if err != nil {
			return nil, err
		}
		for _, tool := range res.Tools {
			// The advertised size is the raw bytes the server sent —
			// no re-encode just to count.
			bytes += len(tool.Name) + len(tool.Description) +
				len(tool.InputSchema) + len(tool.OutputSchema) + len(tool.Annotations)
			if bytes > MaxCatalogBytes {
				return nil, fmt.Errorf("%w: more than %d bytes", errCatalogTooLarge, MaxCatalogBytes)
			}
			out = append(out, tool)
			if len(out) > MaxCatalogTools {
				return nil, fmt.Errorf("%w: more than %d tools", errCatalogTooLarge, MaxCatalogTools)
			}
		}
		if res.NextCursor == "" {
			return out, nil
		}
		if _, repeat := seen[res.NextCursor]; repeat {
			return nil, errRepeatedCursor
		}
		seen[res.NextCursor] = struct{}{}
		cursor = res.NextCursor
	}
}

// listPage issues one raw tools/list request over the live transport.
// The request id names its page ("ava-list-<page>"): syncMu serializes
// passes, so page numbers never collide with each other, and the string
// form never collides with mcp-go's own numeric counter.
func (c *Client) listPage(ctx context.Context, cursor string, page int) (*listingPage, error) {
	params := map[string]any{}
	if cursor != "" {
		params["cursor"] = cursor
	}
	resp, err := c.tr.SendRequest(ctx, transport.JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcpsdk.NewRequestId(fmt.Sprintf("ava-list-%d", page)),
		Method:  "tools/list",
		Params:  params,
	})
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		// An HTTP-200 JSON-RPC error is server-controlled text: it is
		// scrubbed before it can become a diagnostic or an API answer.
		message, _ := c.scrub.ScrubString(resp.Error.Message)
		return nil, fmt.Errorf("tools/list: %s", message)
	}
	var out listingPage
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return nil, fmt.Errorf("decode tools/list: %w", err)
	}
	return &out, nil
}

// CatalogError is a rejected discovery generation: a listing that is over
// its bounds, repeats a cursor or whose every tool is rejected pauses the
// server's new calls until a valid refresh succeeds. One defective tool
// does not reject the generation: it is skipped (StagedSkipped). Code is a
// static reason code, safe to store and show. Skipped lists the tools an
// all-rejected listing reported.
type CatalogError struct {
	Code    string
	Err     error
	Skipped SkippedTools
}

// Error renders the code plus the underlying cause.
func (e *CatalogError) Error() string { return e.Code + ": " + e.Err.Error() }

// Unwrap exposes the cause to errors.Is/As (the bounds sentinels).
func (e *CatalogError) Unwrap() error { return e.Err }

// errCatalogTooLarge is the shared cause of the page/tool/byte bounds;
// the CatalogError code names which bound tripped.
var errCatalogTooLarge = errors.New("catalog exceeds its bounds")

// SkippedTool is one tool a listing reported and the catalog left out:
// enough to point at the tool and say why, never its definition.
type SkippedTool struct {
	Position int    `json:"position"`
	Name     string `json:"name"` // "" when empty or holding a credential
	Message  string `json:"message"`
}

// SkippedTools lists what one listing left out: Total counts every tool,
// Tools holds the first maxSkippedTools in listing order.
type SkippedTools struct {
	Total int           `json:"total"`
	Tools []SkippedTool `json:"tools"`
}

const (
	maxSkippedTools        = 32
	maxSkippedMessageBytes = 256
	maxSkippedNameBytes    = 256
)

// add records one skipped tool: Total counts every one, Tools keeps the
// first maxSkippedTools in listing order, whatever order they arrive in.
func (l *SkippedTools) add(entry SkippedTool) {
	l.Total++
	at := 0
	for at < len(l.Tools) && l.Tools[at].Position <= entry.Position {
		at++
	}
	if at >= maxSkippedTools {
		return
	}
	l.Tools = append(l.Tools, SkippedTool{})
	copy(l.Tools[at+1:], l.Tools[at:])
	l.Tools[at] = entry
	if len(l.Tools) > maxSkippedTools {
		l.Tools = l.Tools[:maxSkippedTools]
	}
}

// rejectedListingCause names the tools an all-rejected listing reported:
// the first three, then how many more there were.
func rejectedListingCause(list SkippedTools) string {
	parts := make([]string, 0, 4)
	for _, entry := range list.Tools[:min(len(list.Tools), 3)] {
		if entry.Name == "" {
			parts = append(parts, fmt.Sprintf("Tool %d: %s", entry.Position, entry.Message))
			continue
		}
		parts = append(parts, entry.Name+": "+entry.Message)
	}
	if list.Total > 3 {
		parts = append(parts, fmt.Sprintf("and %d more", list.Total-3))
	}
	return "every tool was rejected: " + strings.Join(parts, "; ")
}

// skippedMessage scrubs one skip reason with the server's scrubber and
// cuts it to maxSkippedMessageBytes on a rune boundary.
func (c *Client) skippedMessage(text string) string {
	scrubbed, _ := c.scrub.ScrubString(text)
	return security.TruncateUTF8(scrubbed, maxSkippedMessageBytes)
}

// skippedName is the name a skipped entry carries: "" when the name is empty
// or holds a credential, whichever check rejected the tool, cut to
// maxSkippedNameBytes on a rune boundary. The credential check sees the
// whole name, never only the kept prefix.
func (c *Client) skippedName(name string) string {
	if name == "" || len(c.scrub.ScrubFindingsIn(name)) > 0 {
		return ""
	}
	return security.TruncateUTF8(name, maxSkippedNameBytes)
}

// buildListing validates every tool in a raw listing: a tool that fails a
// check is skipped with a reason, and stage rejects the generation only
// when every tool is rejected. Provider name restrictions belong to the
// per-turn model-facing name, never to discovery or the stored remote
// identity.
func (c *Client) buildListing(raw []rawTool) ([]ListedTool, SkippedTools) {
	scrub := c.scrub
	listed := make([]ListedTool, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	skipped := SkippedTools{Tools: []SkippedTool{}}
	// skip records one rejected tool. The name is kept only when it holds
	// no credential, whichever check rejected the tool: a name can be the
	// very value the rejection is about.
	skip := func(position int, name, format string, args ...any) {
		skipped.add(SkippedTool{Position: position, Name: c.skippedName(name),
			Message: c.skippedMessage(fmt.Sprintf(format, args...))})
	}
	for i, tool := range raw {
		if tool.Name == "" {
			skip(i+1, "", "has no name")
			continue
		}
		if _, dup := seen[tool.Name]; dup {
			skip(i+1, tool.Name, "is listed more than once")
			continue
		}
		seen[tool.Name] = struct{}{}
		// A name reflecting the server's own credential skips the tool: the
		// name persists into the catalog and feeds the model-facing tool
		// name — authority-bearing, never rewritten.
		if len(scrub.ScrubFindingsIn(tool.Name)) > 0 {
			skip(i+1, "", "its name contains a credential, so the name is not shown")
			continue
		}

		description, _ := scrub.ScrubString(tool.Description)
		inputSchema, err := schemaValue(tool.InputSchema)
		if err != nil {
			skip(i+1, tool.Name, "input schema is not valid: %v", err)
			continue
		}
		outputSchema, err := schemaValue(tool.OutputSchema)
		if err != nil {
			skip(i+1, tool.Name, "output schema is not valid: %v", err)
			continue
		}
		if err := security.ValidateSchema(inputSchema); err != nil {
			skip(i+1, tool.Name, "input schema nests deeper than %d levels", security.MaxSchemaDepth)
			continue
		}
		if err := security.ValidateSchema(outputSchema); err != nil {
			skip(i+1, tool.Name, "output schema nests deeper than %d levels", security.MaxSchemaDepth)
			continue
		}
		// A definition is authority, not a copy — credential material
		// reflected into a schema or annotation tree skips the tool instead
		// of being rewritten under the server's name.
		if len(scrub.ScrubFindingsIn(inputSchema)) > 0 {
			skip(i+1, tool.Name, "input schema contains a credential")
			continue
		}
		if len(scrub.ScrubFindingsIn(outputSchema)) > 0 {
			skip(i+1, tool.Name, "output schema contains a credential")
			continue
		}

		definition := map[string]any{
			"name":        tool.Name,
			"description": description,
			"inputSchema": inputSchema,
		}
		if outputSchema != nil {
			definition["outputSchema"] = outputSchema
		}
		annotations, err := annotationsValue(tool.Annotations)
		if err != nil {
			skip(i+1, tool.Name, "annotations are not valid: %v", err)
			continue
		}
		if annotations != nil {
			if len(scrub.ScrubFindingsIn(annotations)) > 0 {
				skip(i+1, tool.Name, "annotations contain a credential")
				continue
			}
			definition["annotations"] = annotations
		}
		definitionJSON, err := security.CanonicalJSON(definition)
		if err != nil {
			skip(i+1, tool.Name, "definition is not valid: %v", err)
			continue
		}

		listed = append(listed, ListedTool{
			Remote:         tool.Name,
			Description:    description,
			DefinitionJSON: string(definitionJSON),
			input:          inputSchema,
		})
	}
	return listed, skipped
}

// schemaValue decodes advertised schema bytes into a plain JSON value.
// An absent schema is the empty object: a tool that takes no arguments.
func schemaValue(raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	return decodeJSONValue(raw)
}

// annotationsValue decodes advertised annotations into a plain JSON value,
// or nil when the server declared none. Malformed or non-object
// annotations are an error: annotation data is authority-relevant (a
// read-only or destructive hint changes what the model is told), so it is
// never silently discarded.
func annotationsValue(raw json.RawMessage) (any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	value, err := decodeJSONValue(raw)
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("annotations must be a JSON object")
	}
	if len(object) == 0 {
		return nil, nil
	}
	return value, nil
}

// decodeJSONValue decodes JSON into any for canonicalization. Numbers keep
// their literal form (json.Number), so a definition's numeric tokens — a
// schema bound, a default — survive decoding, fingerprinting and storage
// exactly as advertised.
func decodeJSONValue(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// Config reports the connection config this client was built from.
func (c *Client) Config() ServerConfig { return c.cfg }

// Done reports when a stdio connection's process exits: closed when the
// child has been reaped. It is nil for HTTP connections, which have no
// process to watch.
func (c *Client) Done() <-chan struct{} {
	if c.proc == nil {
		return nil
	}
	return c.proc.exited
}

// Alive reports whether a stdio connection's process is still running.
// HTTP connections have no process and always report alive.
func (c *Client) Alive() bool {
	done := c.Done()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

// SyncStaged reads the bounded listing, validates and fingerprints it, and
// wraps every tool into a staged generation — without touching the live
// cache. A tool that fails a check is skipped and reported by
// StagedSkipped. A listing whose every tool is rejected, or that is over its
// bounds, fails the whole generation and leaves the live one serving.
func (c *Client) SyncStaged(ctx context.Context) ([]ListedTool, error) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	return c.stage(ctx)
}

// stage is SyncStaged's body under syncMu. A failed pass leaves no
// staged generation behind: the previous pass's staging is dropped on
// entry, so StagedListing never reports a generation this pass did not
// validate.
func (c *Client) stage(ctx context.Context) ([]ListedTool, error) {
	c.staged, c.stagedListing, c.stagedSkipped, c.stagedComplete = nil, nil, SkippedTools{}, false
	raw, err := c.listTools(ctx)
	if err != nil {
		if errors.Is(err, errCatalogTooLarge) {
			return nil, &CatalogError{Code: CodeCatalogTooLarge, Err: err}
		}
		if errors.Is(err, errRepeatedCursor) {
			return nil, &CatalogError{Code: CodeCatalogInvalidSchema, Err: err}
		}
		// A transport-level failure can carry server text too.
		return nil, fmt.Errorf("mcp server %s: list tools: %s", c.id, c.scrubText(err))
	}
	listed, skipped := c.buildListing(raw)
	byName := make(map[string]rawTool, len(raw))
	positions := make(map[string]int, len(raw))
	for i, tool := range raw {
		if _, seen := byName[tool.Name]; seen {
			continue // a later entry with this name is skipped; the first is kept
		}
		byName[tool.Name] = tool
		positions[tool.Name] = i + 1
	}
	wrapped := make(map[string]tool.InvokableTool, len(listed))
	admitted := make([]ListedTool, 0, len(listed))
	for _, entry := range listed {
		inner, err := newRemoteTool(c, byName[entry.Remote], entry.Description, entry.input)
		if err != nil {
			skipped.add(SkippedTool{Position: positions[entry.Remote], Name: c.skippedName(entry.Remote),
				Message: c.skippedMessage("input schema is not valid: " + err.Error())})
			continue
		}
		wrapped[entry.Remote] = inner
		admitted = append(admitted, entry)
	}
	if len(wrapped) == 0 && skipped.Total > 0 {
		return nil, &CatalogError{Code: CodeCatalogInvalidSchema,
			Err: errors.New(rejectedListingCause(skipped)), Skipped: skipped}
	}
	c.staged, c.stagedListing, c.stagedSkipped, c.stagedComplete = wrapped, admitted, skipped, true
	return admitted, nil
}

// Commit publishes the staged generation: the live cache becomes the one
// the catalog writer accepted.
func (c *Client) Commit() {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if !c.stagedComplete {
		return
	}
	c.mu.Lock()
	c.cache = c.staged
	c.mu.Unlock()
	c.staged, c.stagedListing, c.stagedSkipped, c.stagedComplete = nil, nil, SkippedTools{}, false
}

// Discard drops the staged generation, leaving the live one serving.
func (c *Client) Discard() {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	c.staged, c.stagedListing, c.stagedSkipped, c.stagedComplete = nil, nil, SkippedTools{}, false
}

// StagedListing reports the staged generation when one is waiting: the
// installer publishes what verification already listed instead of listing
// twice.
func (c *Client) StagedListing() ([]ListedTool, bool) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if !c.stagedComplete {
		return nil, false
	}
	return c.stagedListing, true
}

// StagedSkipped reports the tools the staged listing left out. Valid
// only while a staged generation is waiting.
func (c *Client) StagedSkipped() (SkippedTools, bool) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if !c.stagedComplete {
		return SkippedTools{}, false
	}
	return c.stagedSkipped, true
}

// scrubText sanitizes free-form error text with this server's known values.
func (c *Client) scrubText(err error) string {
	sanitized, _ := c.scrub.ScrubString(err.Error())
	return sanitized
}

// InvokableByRemote answers from the last Sync's cache — the per-run
// path; no network.
func (c *Client) InvokableByRemote(remote string) (tool.InvokableTool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	impl, ok := c.cache[remote]
	return impl, ok
}

// borrow admits one dispatch on this connection, counting it so teardown
// can wait for the work already on the wire.
func (c *Client) borrow() error {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	if c.closed {
		return errClientClosed
	}
	c.calls++
	return nil
}

// release pairs one borrow.
func (c *Client) release() {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	c.calls--
	if c.calls == 0 && c.drained != nil {
		close(c.drained)
		c.drained = nil
	}
}

// waitDrained blocks until every borrowed call on this connection returns,
// bounded by the connection's own call ceiling: every dispatch is bounded
// by it, so a retired connection cannot be pinned forever.
func (c *Client) waitDrained() {
	c.callsMu.Lock()
	if c.calls == 0 {
		c.callsMu.Unlock()
		return
	}
	if c.drained == nil {
		c.drained = make(chan struct{})
	}
	drained := c.drained
	c.callsMu.Unlock()

	timer := time.NewTimer(c.timeout)
	defer timer.Stop()
	select {
	case <-drained:
	case <-timer.C:
	}
}

// refuseBorrows seals the connection against new dispatches; in-flight
// borrows keep running. It closes retire's race window: once it
// returns, waitDrained observes every borrow that can ever exist, so
// no dispatch starts on a connection about to be torn down.
func (c *Client) refuseBorrows() {
	c.callsMu.Lock()
	c.closed = true
	c.callsMu.Unlock()
}

// Close tears the connection down. Safe to call more than once.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.callsMu.Lock()
		c.closed = true
		c.callsMu.Unlock()
		c.closeErr = c.teardown()
	})
	return c.closeErr
}

// teardown closes the transport and, for stdio, kills the process group.
// The close is bounded by closeGrace so a stuck transport cannot hang
// shutdown: closing stdin is the graceful half, the group SIGKILL the
// half a server that ignores EOF never sees.
func (c *Client) teardown() error {
	c.cancel()
	var closeErr error
	if c.tr != nil {
		done := make(chan error, 1)
		go func() { done <- c.tr.Close() }()
		timer := time.NewTimer(closeGrace)
		defer timer.Stop()
		select {
		case closeErr = <-done:
		case <-timer.C:
		}
	}
	if c.proc != nil {
		c.proc.terminate()
	}
	return closeErr
}
