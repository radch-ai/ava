package mcpauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/security"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// Installed grants: one sealed record per MCP server at
// runtime/mcp-oauth/{server-id}, separate from the static header/env
// blob so a token refresh never rewrites a settings edit. The record is
// bound to the server id, the canonical resource, the issuer and the
// credential generation the row carries; use and writes check that
// binding, so a reused slug or a delayed refresh cannot cross grants.

// Grant entry address and kind in the runtime vault.
const (
	grantEntryPrefix = "mcp-oauth/"
	grantKind        = "mcp-oauth"
)

// Grant errors: static text, safe for a tool error.
var (
	// ErrNoGrant: the server has no managed grant.
	ErrNoGrant = errors.New("no managed oauth grant for this server")
	// ErrGrantStale: the stored grant does not match the row it would
	// serve — another generation, destination or issuer owns it now.
	ErrGrantStale = errors.New("oauth grant no longer matches the server's credentials")
	// ErrGrantRetired: the source was replaced and serves nothing.
	ErrGrantRetired = errors.New("oauth grant retired")
	// ErrNoRefreshToken: the access token expired and nothing renews it.
	ErrNoRefreshToken = errors.New("access token expired and no refresh token is available")
)

// Credential is one installed server's managed OAuth material: the
// binding it was issued under, the client setup, and the current tokens.
type Credential struct {
	ServerID        string      `json:"serverId"`
	Generation      string      `json:"generation"`
	Resource        string      `json:"resource"`
	Endpoint        string      `json:"endpoint"`
	Issuer          string      `json:"issuer"`
	TokenEndpoint   string      `json:"tokenEndpoint"`
	CallbackURL     string      `json:"callbackUrl"`
	ApplicationType string      `json:"applicationType"`
	Client          ClientSetup `json:"client"`
	// AllowPrivateNetwork is the destination approval the sign-in ran
	// under; refresh holds the same network policy.
	AllowPrivateNetwork bool   `json:"allowPrivateNetwork,omitempty"`
	AccessToken         string `json:"accessToken"`
	TokenType           string `json:"tokenType,omitempty"`
	RefreshToken        string `json:"refreshToken,omitempty"`
	// ExpiresAtMicros is the access token's expiry; 0 = the provider
	// gave none, and the token is then never refreshed on a schedule.
	ExpiresAtMicros int64  `json:"expiresAtMicros,omitempty"`
	Scope           string `json:"scope,omitempty"`
}

// GrantEntryName is the vault address of a server's grant.
func GrantEntryName(serverID string) string { return grantEntryPrefix + serverID }

// Secrets lists every secret value in the credential, for redaction.
func (c *Credential) Secrets() []string {
	return nonEmpty(c.Client.ClientSecret, c.AccessToken, c.RefreshToken)
}

// nonEmpty drops the empty strings.
func nonEmpty(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// GrantOptions are the seams of a GrantStore; the zero value takes the
// production HTTP client and clock.
type GrantOptions struct {
	// Client builds the client one request to destination rides;
	// allowPrivateNetwork is the credential's stored approval.
	Client func(destination string, allowPrivateNetwork bool) (*http.Client, error)
	Now    func() time.Time
}

// GrantStore owns the installed grants: sealed storage, the live token
// source shared by every client of one credential generation, and the
// fenced writes a refresh makes.
type GrantStore struct {
	sqlDB  *sql.DB
	vault  *vault.Store
	client func(string, bool) (*http.Client, error)
	now    func() time.Time

	mu      sync.Mutex
	sources map[string]*TokenSource // by server id
}

// NewGrantStore builds the store over sqlDB and the sealed vault.
func NewGrantStore(sqlDB *sql.DB, store *vault.Store, opts GrantOptions) *GrantStore {
	g := &GrantStore{
		sqlDB:   sqlDB,
		vault:   store,
		client:  opts.Client,
		now:     opts.Now,
		sources: make(map[string]*TokenSource),
	}
	if g.client == nil {
		g.client = func(destination string, allowPrivateNetwork bool) (*http.Client, error) {
			return mcp.OAuthClient(destination, allowPrivateNetwork)
		}
	}
	if g.now == nil {
		g.now = time.Now
	}
	return g
}

// Load unseals the stored credential; ErrNoGrant when there is none.
func (s *GrantStore) Load(ctx context.Context, serverID string) (*Credential, error) {
	blob, _, err := s.vault.Get(ctx, vault.NameRuntime, GrantEntryName(serverID))
	if errors.Is(err, vault.ErrNotFound) {
		return nil, ErrNoGrant
	}
	if err != nil {
		return nil, err
	}
	var c Credential
	if err := json.Unmarshal(blob, &c); err != nil {
		return nil, fmt.Errorf("decode oauth grant: %w", err)
	}
	return &c, nil
}

// SealThrough stores c through the caller's open transaction, so a
// grant and the row it serves commit together.
func (s *GrantStore) SealThrough(ctx context.Context, queries *db.Queries, c *Credential) error {
	blob, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return s.vault.PutThrough(ctx, queries, vault.NameRuntime, GrantEntryName(c.ServerID), grantKind, blob, nil)
}

// RemoveThrough deletes the server's grant inside the caller's open
// transaction; a missing grant is not an error.
func (s *GrantStore) RemoveThrough(ctx context.Context, queries *db.Queries, serverID string) error {
	err := s.vault.DeleteThrough(ctx, queries, vault.NameRuntime, GrantEntryName(serverID))
	if errors.Is(err, vault.ErrNotFound) {
		return nil
	}
	return err
}

// Retire stops the live source for serverID: a deleted, switched or
// reauthorized grant never serves or persists again.
func (s *GrantStore) Retire(serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if src := s.sources[serverID]; src != nil {
		src.retired.Store(true)
		delete(s.sources, serverID)
	}
}

// Resolve is the mcpserver.GrantResolver: nothing for a manual row; for
// an oauth row, the source shared by its credential generation — the
// stored grant must still bind to the row's generation and endpoint.
// The private-destination approval is the sealed one bounded by the
// row's current policy: revoking the approval narrows refresh, never
// widens it.
func (s *GrantStore) Resolve(ctx context.Context, row db.McpServer) (mcp.TokenSource, *security.SecretSet, error) {
	if row.AuthMode != mcp.AuthModeOAuth {
		return nil, nil, nil
	}
	rowPrivate := row.AllowPrivateNetwork != 0
	s.mu.Lock()
	cached := s.sources[row.ID]
	s.mu.Unlock()
	if cached != nil && cached.credential.Generation == row.OauthGeneration &&
		cached.credential.Endpoint == row.Url.String && !cached.retired.Load() &&
		cached.allowPrivate == (cached.credential.AllowPrivateNetwork && rowPrivate) {
		return cached, cached.secrets, nil
	}
	c, err := s.Load(ctx, row.ID)
	if err != nil {
		return nil, nil, err
	}
	if c.ServerID != row.ID || c.Generation != row.OauthGeneration ||
		!row.Url.Valid || row.Url.String != c.Endpoint {
		return nil, nil, ErrGrantStale
	}
	effective := c.AllowPrivateNetwork && rowPrivate
	s.mu.Lock()
	if previous := s.sources[row.ID]; previous != nil &&
		!previous.retired.Load() && previous.credential.Generation == c.Generation &&
		previous.allowPrivate == effective &&
		previous.credential.Endpoint == c.Endpoint && previous.credential.ServerID == c.ServerID {
		// Another resolver installed the same generation while this one
		// loaded it: share that source instead of retiring it under an
		// already-served client.
		s.mu.Unlock()
		return previous, previous.secrets, nil
	} else if previous != nil {
		previous.retired.Store(true)
	}
	fresh := newTokenSource(s, c, effective)
	s.sources[row.ID] = fresh
	s.mu.Unlock()
	return fresh, fresh.secrets, nil
}

// persist stores c under the generation fence: the row must still carry
// exactly that generation in oauth mode, or the write fails. usedPrivate
// is the approval the refresh dialed under; a row whose approval was
// withdrawn in the meantime rejects the write rather than seal it.
func (s *GrantStore) persist(ctx context.Context, c *Credential, usedPrivate bool) error {
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin grant write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	row, err := queries.GetMcpServer(ctx, c.ServerID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrGrantStale
	}
	if err != nil {
		return fmt.Errorf("read server %q for grant write: %w", c.ServerID, err)
	}
	if row.AuthMode != mcp.AuthModeOAuth || row.OauthGeneration != c.Generation || row.Url.String != c.Endpoint {
		return ErrGrantStale
	}
	if usedPrivate && row.AllowPrivateNetwork == 0 {
		return ErrGrantStale
	}
	blob, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := s.vault.ReplaceThrough(ctx, queries, vault.NameRuntime,
		GrantEntryName(c.ServerID), blob, nil); err != nil {
		return fmt.Errorf("store refreshed oauth grant: %w", err)
	}
	return tx.Commit()
}

// Staged is a credential prepared for installation: the live source
// its clients will share, and the holder a verification client dials
// with. Nothing is registered until Adopt.
type Staged struct {
	source *TokenSource
	holder *TokenHolder
}

// Holder is the TokenSource a verification client carries: it answers
// the credential's access token until Adopt swaps in the live source.
func (st *Staged) Holder() *TokenHolder { return st.holder }

// Secrets is the credential's live redaction set.
func (st *Staged) Secrets() *security.SecretSet { return st.source.secrets }

// Stage prepares an uninstalled credential for verification.
func (s *GrantStore) Stage(c *Credential) *Staged {
	return &Staged{
		source: newTokenSource(s, c, c.AllowPrivateNetwork),
		holder: newTokenHolder(fixedTokens(c.AccessToken)),
	}
}

// Adopt registers a staged credential under its server once its row
// committed, retires whatever source served that server before, and
// hands the verified connection the live source.
func (s *GrantStore) Adopt(staged *Staged) {
	s.mu.Lock()
	if previous := s.sources[staged.source.credential.ServerID]; previous != nil {
		previous.retired.Store(true)
	}
	s.sources[staged.source.credential.ServerID] = staged.source
	s.mu.Unlock()
	staged.holder.swap(staged.source)
}
