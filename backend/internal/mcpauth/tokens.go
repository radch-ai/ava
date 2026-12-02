package mcpauth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/security"
)

// refreshSkew: a token this close to its expiry is refreshed before it
// is handed out, so a request started now does not run past it.
const refreshSkew = 10 * time.Second

// TokenSource is the per-connection access-token source: one per
// installed credential generation, shared by every client built for
// it. It refreshes an expiring token when a refresh token exists,
// serializes concurrent refreshes, and persists a rotated record before
// the replacement token reaches any caller. Errors are static.
type TokenSource struct {
	store      *GrantStore
	credential Credential // the binding and client setup; never tokens
	secrets    *security.SecretSet
	gate       *semaphore.Weighted
	// allowPrivate is the effective private-destination approval: the
	// sealed grant's approval bounded by the row's current one. A
	// revoked approval builds a new source instead of widening this
	// one, so the field is immutable after construction.
	allowPrivate bool

	mu        sync.Mutex
	access    string
	refresh   string
	scope     string
	expiresAt time.Time
	hasExpiry bool
	// retained holds the bounded spellings the redaction set keeps,
	// including rotated-out tokens still carried by in-flight calls.
	retained []string

	retired atomic.Bool
}

// fixedTokens always answers one token: the source of a grant still
// being verified, before it is installed.
type fixedTokens string

// Token answers the fixed token.
func (f fixedTokens) Token(context.Context) (string, error) { return string(f), nil }

// newTokenSource builds the live source for an installed credential.
// allowPrivate is the approval a refresh may use, already bounded by the
// server row's current destination policy.
func newTokenSource(store *GrantStore, c *Credential, allowPrivate bool) *TokenSource {
	t := &TokenSource{
		store:        store,
		secrets:      security.NewSecretSet(),
		gate:         semaphore.NewWeighted(1),
		allowPrivate: allowPrivate,
		credential: Credential{
			ServerID: c.ServerID, Generation: c.Generation, Resource: c.Resource,
			Endpoint: c.Endpoint, Issuer: c.Issuer, TokenEndpoint: c.TokenEndpoint,
			CallbackURL: c.CallbackURL, ApplicationType: c.ApplicationType,
			AllowPrivateNetwork: c.AllowPrivateNetwork,
			Client:              c.Client,
		},
	}
	t.apply(c)
	return t
}

// retainedSecretValues bounds the rotated-out spellings a source keeps
// redacting: the client secret plus two rotations of access+refresh,
// newest last. Older values leave with the generations that carried
// them.
const retainedSecretValues = 9

// apply publishes c's tokens. The caller holds mu or exclusivity.
func (t *TokenSource) apply(c *Credential) {
	t.access, t.refresh = c.AccessToken, c.RefreshToken
	t.scope = c.Scope
	t.hasExpiry = c.ExpiresAtMicros > 0
	if t.hasExpiry {
		t.expiresAt = time.UnixMicro(c.ExpiresAtMicros)
	}
	// A rotation must not unlearn values earlier in-flight requests
	// still carry: the set keeps the latest few and gains the new ones.
	values := append(append([]string{}, t.retained...), c.Secrets()...)
	if len(values) > retainedSecretValues {
		values = values[len(values)-retainedSecretValues:]
	}
	t.retained = values
	t.secrets.Replace(values)
}

// usable reports the current token while it is present and not
// expiring. A token without an expiry never triggers a refresh.
func (t *TokenSource) usable() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.access == "" {
		return "", false
	}
	if t.hasExpiry && !t.store.now().Add(refreshSkew).Before(t.expiresAt) {
		return "", false
	}
	return t.access, true
}

// Token returns a valid access token for the bound resource.
func (t *TokenSource) Token(ctx context.Context) (string, error) {
	if t.retired.Load() {
		return "", ErrGrantRetired
	}
	if token, ok := t.usable(); ok {
		return token, nil
	}
	// One refresh per generation at a time; a waiter stops when its own
	// context does, and re-reads once the refresh in front of it lands.
	if err := t.gate.Acquire(ctx, 1); err != nil {
		return "", fmt.Errorf("access token: %w", err)
	}
	defer t.gate.Release(1)
	if t.retired.Load() {
		return "", ErrGrantRetired
	}
	if token, ok := t.usable(); ok {
		return token, nil
	}
	t.mu.Lock()
	refreshToken := t.refresh
	previousScope := t.scope
	t.mu.Unlock()
	if refreshToken == "" {
		return "", ErrNoRefreshToken
	}
	hc, err := t.store.client(t.credential.TokenEndpoint, t.allowPrivate)
	if err != nil {
		return "", err
	}
	md := &ServerMetadata{Issuer: t.credential.Issuer, TokenEndpoint: t.credential.TokenEndpoint}
	refreshCtx, cancel := context.WithTimeout(ctx, requestBudget)
	rotated, err := RefreshGrant(refreshCtx, md, &t.credential.Client, refreshToken, t.credential.Resource, hc)
	cancel()
	if err != nil {
		return "", err
	}
	next := t.credential
	next.AccessToken, next.TokenType, next.Scope = rotated.AccessToken, rotated.TokenType, rotated.Scope
	// RFC 6749 §5.1: an omitted scope means the grant is unchanged.
	if next.Scope == "" {
		next.Scope = previousScope
	}
	// The stored approval follows the one the refresh actually used: an
	// approval revoked after the sign-in tightens the grant instead of
	// being resurrected by the rotation.
	next.AllowPrivateNetwork = t.allowPrivate
	// An answer that carries no refresh token keeps the previous one.
	next.RefreshToken = rotated.RefreshToken
	if next.RefreshToken == "" {
		next.RefreshToken = refreshToken
	}
	if rotated.ExpiresIn > 0 {
		next.ExpiresAtMicros = t.store.now().
			Add(time.Duration(rotated.ExpiresIn) * time.Second).UnixMicro()
	}
	// Durable before visible: a storage failure publishes nothing, and
	// a failed fence retires this source for good. The write outlives
	// the caller's cancellation — a rotation the provider already
	// answered must be sealed, not lost with a cancelled tool call.
	if t.retired.Load() {
		return "", ErrGrantRetired
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestBudget)
	err = t.store.persist(persistCtx, &next, t.allowPrivate)
	cancel()
	if err != nil {
		if errors.Is(err, ErrGrantStale) {
			t.retired.Store(true)
		}
		return "", err
	}
	t.mu.Lock()
	t.apply(&next)
	t.mu.Unlock()
	return next.AccessToken, nil
}

// TokenHolder is a TokenSource whose backing source can be swapped: a
// grant is verified with a fixed access token and, once its credential
// committed, the same connection keeps serving through the
// generation's live source.
type TokenHolder struct {
	mu  sync.RWMutex
	src mcp.TokenSource
}

// newTokenHolder returns a holder answering src until swap.
func newTokenHolder(src mcp.TokenSource) *TokenHolder { return &TokenHolder{src: src} }

// Token answers the current source.
func (h *TokenHolder) Token(ctx context.Context) (string, error) {
	h.mu.RLock()
	src := h.src
	h.mu.RUnlock()
	return src.Token(ctx)
}

// swap replaces the backing source.
func (h *TokenHolder) swap(src mcp.TokenSource) {
	h.mu.Lock()
	h.src = src
	h.mu.Unlock()
}
