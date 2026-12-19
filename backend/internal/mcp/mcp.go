// Package mcp is the seam between ava's tool catalog and MCP servers: it
// turns a server config into live eino invokables and owns their lifetime.
//
// Two transports: streamable HTTP, and stdio — a local process ava spawns
// and owns (minimal environment by default, process group killed on
// teardown). The model sees per-turn `<prefix>__<tool>` names built
// from the server's stored prefix; the catalog id {id}:{remoteName}
// retains the remote identity; secrets arrive already
// unsealed and are handed only to the transport. A server that is down is
// an error the caller records — never a boot failure and never a retry
// loop owned by this package.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/radch-ai/ava/backend/internal/security"
)

const (
	// DefaultTimeout bounds one tool call when the server config has none.
	DefaultTimeout = 30 * time.Second
	// VerifyTimeout bounds install-time connection checks — create,
	// patch re-verify, refresh and enable-reconnect. Those run inside an
	// API request whose http.Server WriteTimeout is 15s, so the check
	// must answer before the connection dies; runtime tool calls still
	// honor the configured timeout.
	VerifyTimeout = 10 * time.Second
	// ConnectTimeout caps connection establishment and the TLS
	// handshake at a fixed 10 seconds; any shorter remaining request or
	// invocation budget applies through the context.
	ConnectTimeout = 10 * time.Second
	// DiscoveryTimeout bounds one boot-time discovery pass, including
	// every paginated protocol exchange.
	DiscoveryTimeout = 10 * time.Second
	// closeGrace bounds how long transport Close may block.
	closeGrace = 3 * time.Second
	// maxModelNameLen keeps a minted tool name inside every supported
	// provider's cap: Anthropic Messages accepts names up to 128
	// characters, so a name valid here is valid on all of them.
	maxModelNameLen = 128
	// MaxResponseBytes bounds one logical call's decoded response body,
	// protocol framing included.
	MaxResponseBytes = 2 << 20
	// maxErrorBodyBytes bounds a non-success response body, which mcp-go
	// folds into an error string: the partial buffer must never become a
	// model-visible payload.
	maxErrorBodyBytes = 64 << 10
)

// Transports accepted for a stored server config (SSE is rejected).
const (
	TransportStdio = "stdio"
	TransportHTTP  = "http"
)

// Owners of an http connection's Authorization header. The empty value
// means manual, the pre-OAuth default.
const (
	AuthModeManual = "manual"
	AuthModeOAuth  = "oauth"
)

// TokenSource supplies a valid access token for the bound MCP resource,
// refreshing it when needed. Implementations are safe for concurrent
// use and bound each caller's context for any network work. An error is
// an ordinary transport failure: the request is not dispatched and
// nothing is retried.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// ServerConfig is one mcp_servers row resolved for connection. Header and
// env values are already unsealed by the caller; this package never
// touches the vault. The two policy flags are administrator approvals
// recorded on the row — nothing model-supplied reaches them — and are
// http-only: a stdio server has no endpoint to classify.
type ServerConfig struct {
	ID        string            // the server's id (immutable)
	Transport string            // TransportHTTP | TransportStdio
	URL       string            // http: streamable HTTP endpoint
	Command   string            // stdio: executable
	Args      []string          // stdio: arguments
	Env       map[string]string // stdio: sealed values handed to the child
	// InheritEnv hands the child ava's own environment (incl. its
	// secrets master key) before Env. Default false: minimal env only.
	InheritEnv bool
	Headers    map[string]string // http: request headers, credentials included
	Timeout    time.Duration     // per-call deadline; 0 => DefaultTimeout
	// AllowPrivateNetwork approves loopback/LAN destinations for this
	// endpoint. Link-local and metadata destinations stay denied.
	AllowPrivateNetwork bool
	// AllowPlaintext approves credentials over HTTP (not HTTPS) to a
	// loopback/LAN endpoint. Credential-free HTTP needs no approval;
	// public HTTP stays credential-free.
	AllowPlaintext bool
	// AuthMode names the owner of the Authorization header: manual (or
	// empty, the default — the sealed headers) or oauth (Tokens). The
	// two never share the header; a stdio server has neither.
	AuthMode string
	// OAuthGeneration is the opaque credential generation the managed
	// grant was activated under; part of a connection's identity.
	OAuthGeneration string
	// Tokens supplies the managed access token; required for oauth.
	Tokens TokenSource
	// TokenSecrets holds the managed grant's live secret values, so
	// every redaction view built around this connection follows a
	// rotation. Nil for manual connections.
	TokenSecrets *security.SecretSet
}

// CatalogID is the DB-only catalog id: "{id}:{remoteName}".
func CatalogID(serverID, remote string) string { return serverID + ":" + remote }

// maxServerPrefixLen caps a server's model-facing tool prefix, so the
// prefix, "__" and a tool's own name stay inside the providers'
// 128-character tool-name limit.
const maxServerPrefixLen = 32

// ServerPrefix derives a server's tool prefix from its stored name: each
// character outside A-Z a-z 0-9 _ - becomes "_", a run of them — an
// allowed "_" included — is one "_", the ends are trimmed of "_", case
// is kept, and the result is cut to maxServerPrefixLen and trimmed
// again. A name that passed api.CheckServerName never yields "".
func ServerPrefix(name string) string {
	prefix := sanitizeRunes(name)
	if len(prefix) > maxServerPrefixLen {
		prefix = strings.TrimRight(prefix[:maxServerPrefixLen], "_")
	}
	return prefix
}

// sanitizeRunes replaces every character outside A-Z a-z 0-9 - with "_",
// collapses every run of them — an allowed "_" included — to one "_",
// and trims "_" from both ends. Case and "-" are kept.
func sanitizeRunes(s string) string {
	var b strings.Builder
	filler := false // the previous character already wrote its "_"
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-':
			b.WriteRune(r)
			filler = false
		default:
			if !filler {
				b.WriteByte('_')
			}
			filler = true
		}
	}
	return strings.Trim(b.String(), "_")
}

// ToolName is the model-facing name of one remote tool: the server's
// stored prefix, "__", and the sanitised remote name cut so the whole
// stays within maxModelNameLen. A remote that sanitises to nothing is
// advertised as "<prefix>__".
func ToolName(prefix, remote string) string {
	room := maxModelNameLen - len(prefix) - 2
	if room < 0 {
		room = 0
	}
	tool := sanitizeRunes(remote)
	if len(tool) > room {
		tool = tool[:room]
	}
	return prefix + "__" + tool
}

func (c ServerConfig) timeout() time.Duration {
	if c.Timeout <= 0 {
		return DefaultTimeout
	}
	return c.Timeout
}

// KnownSecrets lists the credential values this server's connection
// carries — sealed headers for http, sealed env values for stdio — in
// every spelling that can reach a wire or a log.
func (c ServerConfig) KnownSecrets() []string {
	values := make([]string, 0, len(c.Headers)+len(c.Env))
	for _, v := range c.Headers {
		values = append(values, v)
	}
	for _, v := range c.Env {
		values = append(values, v)
	}
	return security.CredentialForms(values)
}

// validate requires a usable endpoint for http, and a command for stdio.
// The fields of the other transport are rejected, not silently ignored:
// a config that carries both is a caller mistake the operator must hear
// about. The url rules: credentials never ride a URL — they ride the
// sealed header channel.
func (c ServerConfig) validate() error {
	switch c.Transport {
	case TransportStdio:
		if strings.TrimSpace(c.Command) == "" {
			return errors.New("stdio transport needs a command")
		}
		if c.URL != "" {
			return errors.New("stdio transport takes no endpoint url")
		}
		if len(c.Headers) > 0 {
			return errors.New("stdio transport takes no request headers")
		}
		if c.AllowPrivateNetwork || c.AllowPlaintext {
			return errors.New("stdio transport has no destination approvals")
		}
		if c.AuthMode != "" && c.AuthMode != AuthModeManual {
			return errors.New("stdio transport takes no managed oauth grant")
		}
		return nil
	case TransportHTTP:
		if c.Command != "" || len(c.Args) > 0 || len(c.Env) > 0 || c.InheritEnv {
			return errors.New("http transport takes no command, args or environment")
		}
		u, err := url.Parse(c.URL)
		if err != nil {
			return fmt.Errorf("streamable HTTP endpoint must be a valid url: %w", err)
		}
		if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("streamable HTTP endpoint must be an http(s) url")
		}
		if u.User != nil {
			return errURLCredentials
		}
		switch c.AuthMode {
		case "", AuthModeManual:
			if c.Tokens != nil || c.OAuthGeneration != "" {
				return errors.New("manual transport carries no managed oauth grant")
			}
		case AuthModeOAuth:
			if c.Tokens == nil || c.OAuthGeneration == "" {
				return errors.New("oauth transport needs a token source and a credential generation")
			}
			for key := range c.Headers {
				if strings.EqualFold(key, "Authorization") {
					return errAuthorizationOwned
				}
			}
		default:
			return fmt.Errorf("unsupported auth mode %q", c.AuthMode)
		}
		return nil
	default:
		return fmt.Errorf("unsupported transport %q", c.Transport)
	}
}

// Validate applies the transport rules to one fully folded config: the
// single rule every server input passes through, whatever its caller
// answers on failure.
func (c ServerConfig) Validate() error {
	if err := c.validate(); err != nil {
		return &ConfigError{err}
	}
	return nil
}

// ConfigError wraps a config the transport rules reject: a permanent
// failure the operator must fix, never a transient connection problem.
// Its message is the transport rule's text, unchanged.
type ConfigError struct{ Err error }

func (e *ConfigError) Error() string { return e.Err.Error() }
func (e *ConfigError) Unwrap() error { return e.Err }

// errURLCredentials rejects stored endpoints that carry userinfo:
// stdlib would turn it into an unapproved Basic-auth header.
var errURLCredentials = errors.New(
	"credential-bearing URL userinfo is not allowed: pass credentials via sealed headers")

// errAuthorizationOwned: the managed grant owns the Authorization
// header of an oauth connection; a static one would compete with it.
var errAuthorizationOwned = errors.New(
	"a static Authorization header and the managed oauth grant cannot both own the header")

// sameConfig reports whether a cached client already serves cfg. Secret
// maps and args are compared by value; Timeout compares the effective
// value and the policy flags are part of a connection's identity.
func sameConfig(a, b ServerConfig) bool {
	return a.Transport == b.Transport &&
		a.URL == b.URL &&
		a.Command == b.Command &&
		slices.Equal(a.Args, b.Args) &&
		a.InheritEnv == b.InheritEnv &&
		maps.Equal(a.Env, b.Env) &&
		maps.Equal(a.Headers, b.Headers) &&
		a.timeout() == b.timeout() &&
		a.AllowPrivateNetwork == b.AllowPrivateNetwork &&
		a.AllowPlaintext == b.AllowPlaintext &&
		a.AuthMode == b.AuthMode &&
		a.OAuthGeneration == b.OAuthGeneration
}

// Manager owns the live clients, one per server id.
type Manager struct {
	mu      sync.Mutex
	clients map[string]*Client
}

// NewManager returns an empty manager.
func NewManager() *Manager {
	return &Manager{clients: make(map[string]*Client)}
}

// BoundedDial dials under the install-time budget: min(ctx deadline,
// cfg timeout, VerifyTimeout). Create, patch re-verify, refresh and
// enable-reconnect go through it so a slow or dead server answers the
// request instead of outliving the http.Server write deadline. Cancelling
// the returned client's context is safe: the transport lifetime is
// manager-owned, not derived from the dial context.
func BoundedDial(ctx context.Context, cfg ServerConfig) (*Client, error) {
	dialCtx, cancel := context.WithTimeout(ctx, min(cfg.timeout(), VerifyTimeout))
	defer cancel()
	return Dial(dialCtx, cfg)
}

// Connect returns the live client for cfg.ID, dialing when needed.
//
// A config that differs from the cached one (any connection-affecting field)
// replaces the cached client only after the new dial succeeds; a failed dial
// leaves the old client serving. Dialing runs outside the manager lock: one
// slow handshake must not stall `Get` (the per-run lookup) or connects for
// other servers. A race between two dials for the same id resolves in Adopt:
// the first installed client wins and the loser is closed.
func (m *Manager) Connect(ctx context.Context, cfg ServerConfig) (*Client, error) {
	if cached, ok := m.Get(cfg.ID); ok && cached.Alive() && sameConfig(cached.cfg, cfg) {
		return cached, nil
	}
	client, err := Dial(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("mcp server %s: %w", cfg.ID, err)
	}
	return m.Adopt(cfg, client), nil
}

// Adopt installs an already-connected client under cfg.ID and returns
// the client now live for it: the given one, unless a concurrent caller
// installed an equivalent config first — then the given client is closed
// and the existing one returned. A cached client for a different config
// is replaced here; the replaced client is retired, not aborted, so calls
// already dispatched on it finish on the connection they started on.
// Adopt takes ownership of c.
func (m *Manager) Adopt(cfg ServerConfig, c *Client) *Client {
	c.mgr = m
	m.mu.Lock()
	var replaced *Client
	if existing, ok := m.clients[cfg.ID]; ok {
		if sameConfig(existing.cfg, cfg) && existing.Alive() {
			m.mu.Unlock()
			_ = c.Close()
			return existing
		}
		replaced = existing
	}
	m.clients[cfg.ID] = c
	m.mu.Unlock()
	// Teardown runs outside the map lock: a slow transport close must
	// not stall another server's lookup or dial.
	if replaced != nil {
		go retire(replaced)
	}
	return c
}

// retire waits for a replaced client's borrowed calls — bounded by the
// connection's own call ceiling, since every dispatch is bounded by it —
// and only then tears the connection down. A refresh therefore never
// aborts work already on the wire. Borrows are refused first: no
// dispatch can start between the drain and the teardown.
func retire(c *Client) {
	c.refuseBorrows()
	c.waitDrained()
	_ = c.Close()
}

// Replace installs c under cfg.ID unconditionally and retires whatever
// client served it. Adopt resolves racing dials by equivalence — it
// refuses to replace an equivalent config — so a caller that knows the
// cached connection is dead (a dropped session) uses this instead.
func (m *Manager) Replace(cfg ServerConfig, c *Client) *Client {
	c.mgr = m
	m.mu.Lock()
	replaced := m.clients[cfg.ID]
	m.clients[cfg.ID] = c
	m.mu.Unlock()
	if replaced != nil {
		go retire(replaced)
	}
	return c
}

// Get returns the cached client for id without dialing.
func (m *Manager) Get(id string) (*Client, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	client, ok := m.clients[id]
	return client, ok
}

// Close drops and tears down the client for id. Unknown ids are a no-op.
// Unlike the retirement paths, shutdown owns the abort: teardown is
// immediate, without refuse-then-drain.
func (m *Manager) Close(id string) {
	m.mu.Lock()
	client, ok := m.clients[id]
	delete(m.clients, id)
	m.mu.Unlock()
	if ok {
		_ = client.Close()
	}
}

// CloseAll tears down every cached client (boot shutdown path).
func (m *Manager) CloseAll() {
	m.mu.Lock()
	clients := make([]*Client, 0, len(m.clients))
	for id, client := range m.clients {
		clients = append(clients, client)
		delete(m.clients, id)
	}
	m.mu.Unlock()
	for _, client := range clients {
		_ = client.Close()
	}
}

// Diagnostic reason codes: static, payload-free, and
// shared by the catalog admission and the server row's diagnostics.
const (
	CodeCatalogInvalidSchema = "catalog_invalid_schema"
	CodeCatalogTooLarge      = "catalog_too_large"
	CodeDestinationDenied    = "destination_denied"
	CodeInsecureCredentials  = "insecure_credentials"
	CodeResponseTooLarge     = "response_too_large"
	CodeTransient            = "transient"
)
