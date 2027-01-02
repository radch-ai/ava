package mcpauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// Pending sign-ins: one row per prepared attempt, its sensitive payload
// sealed at runtime/mcp-oauth-attempt/{id}. The row carries digests and
// lifecycle only. The lifecycle is setup -> ready -> claimed and every
// transition is a fenced UPDATE, so two callbacks can never both claim.

// Attempt lifecycle states, as stored.
const (
	AttemptSetup   = "setup"
	AttemptReady   = "ready"
	AttemptClaimed = "claimed"
)

// Target kinds.
const (
	TargetCatalog = "catalog"
	TargetServer  = "server"
	// TargetDraft signs in a dialog's unsaved install: the target
	// carries the dialog's own fields, and nothing is stored until the
	// callback commits.
	TargetDraft = "draft"
)

// AttemptLifetime is exactly how long a prepared sign-in stays usable,
// counted from preparation — start and the callback never extend it.
const AttemptLifetime = 10 * time.Minute

// Attempt errors: static text.
var (
	ErrAttemptNotFound = errors.New("sign-in attempt not found or expired")
	ErrAttemptState    = errors.New("sign-in attempt is not in the expected state")
	ErrAttemptBinding  = errors.New("sign-in attempt does not belong to this browser")
)

// Attempt entry address and kind in the runtime vault.
const (
	attemptEntryPrefix = "mcp-oauth-attempt/"
	attemptKind        = "mcp-oauth-attempt"
)

// Target is what a sign-in installs or reauthorizes.
type Target struct {
	Kind string `json:"kind"` // TargetCatalog | TargetServer | TargetDraft
	Ref  string `json:"ref"`  // catalog name, installed server id, or draft UUID
	// Endpoint is the MCP endpoint the grant must bind to.
	Endpoint string `json:"endpoint"`
	// A new install: its display name, the tool prefix generated from
	// that name at prepare, the catalog snapshot and the destination
	// approvals.
	Name                string                        `json:"name,omitempty"`
	ToolPrefix          string                        `json:"toolPrefix,omitempty"`
	Detail              *apitypes.CatalogServerDetail `json:"detail,omitempty"`
	AllowPrivateNetwork bool                          `json:"allowPrivateNetwork,omitempty"`
	AllowPlaintext      bool                          `json:"allowPlaintext,omitempty"`
	// A draft install: the dialog's own connection fields, carried
	// through the sealed attempt to the commit that writes them.
	Headers   map[string]string `json:"headers,omitempty"`
	TimeoutMs *int64            `json:"timeoutMs,omitempty"`
	// An installed server: the stored auth the commit is fenced on.
	// Its static headers are read at commit time, never sealed into the
	// pending attempt.
	ExpectAuthMode   string `json:"expectAuthMode,omitempty"`
	ExpectGeneration string `json:"expectGeneration,omitempty"`
}

// DisplayName is the plugin title a failure return names: the catalog
// entry's title, its registry name, or nothing for an installed server
// (whose own page supplies its name).
func (t Target) DisplayName() string {
	if t.Detail != nil {
		if t.Detail.Title != "" {
			return t.Detail.Title
		}
		return t.Detail.Name
	}
	return t.Name
}

// AttemptPayload is the sealed material of one pending sign-in.
type AttemptPayload struct {
	AttemptID       string         `json:"attemptId"`
	State           string         `json:"state"` // the value the provider echoes back
	SessionID       string         `json:"sessionId"`
	BindingDigest   string         `json:"bindingDigest"` // sha256 of the browser-binding cookie value
	Verifier        string         `json:"verifier"`
	CallbackURL     string         `json:"callbackUrl"`
	ReturnTo        string         `json:"returnTo"`
	Issuer          string         `json:"issuer"`
	Metadata        ServerMetadata `json:"metadata"`
	Client          *ClientSetup   `json:"client,omitempty"` // nil until advanced setup completes
	Resource        string         `json:"resource"`
	Scopes          []string       `json:"scopes,omitempty"`
	ApplicationType string         `json:"applicationType"`
	Target          Target         `json:"target"`
	CreatedAt       time.Time      `json:"createdAt"`
}

// randomToken returns n bytes of crypto randomness, base64url.
func randomToken(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// newGeneration mints an opaque credential generation.
func newGeneration() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// digest is the lookup form of a secret value.
func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// nowMicros is the service clock in the row's timestamp form.
func (s *Service) nowMicros() int64 { return s.now().UnixMicro() }

// live reports whether the row has not passed its expiry.
func live(row db.McpOauthAttempt, now int64) bool { return row.ExpiresAt > now }

// createAttempt stores a new attempt and its sealed payload in one
// transaction: a row without its payload, or the reverse, never exists.
func (s *Service) createAttempt(ctx context.Context, payload *AttemptPayload, lifecycle string) error {
	blob, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin attempt: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	var serverID sql.NullString
	if payload.Target.Kind == TargetServer {
		serverID = sql.NullString{String: payload.Target.Ref, Valid: true}
	}
	now := s.nowMicros()
	if err := queries.CreateMcpOAuthAttempt(ctx, db.CreateMcpOAuthAttemptParams{
		ID:          payload.AttemptID,
		StateDigest: digest(payload.State),
		TargetKind:  payload.Target.Kind,
		TargetRef:   payload.Target.Ref,
		ServerID:    serverID,
		State:       lifecycle,
		CreatedAt:   now,
		ExpiresAt:   now + AttemptLifetime.Microseconds(),
	}); err != nil {
		return fmt.Errorf("store attempt: %w", err)
	}
	if err := s.vault.PutThrough(ctx, queries, vault.NameRuntime,
		attemptEntryPrefix+payload.AttemptID, attemptKind, blob, nil); err != nil {
		return fmt.Errorf("seal attempt: %w", err)
	}
	return tx.Commit()
}

// loadAttempt reads an owned attempt: the row must exist and be live.
func (s *Service) loadAttempt(ctx context.Context, id, sessionID string) (db.McpOauthAttempt, *AttemptPayload, error) {
	row, payload, err := s.readAttempt(ctx, "read attempt",
		func(queries *db.Queries) (db.McpOauthAttempt, error) {
			return queries.GetMcpOAuthAttempt(ctx, id)
		})
	if err != nil {
		return db.McpOauthAttempt{}, nil, err
	}
	// Another session's attempt reads as absent: ownership is never
	// disclosed.
	if !live(row, s.nowMicros()) || payload.SessionID != sessionID {
		return db.McpOauthAttempt{}, nil, ErrAttemptNotFound
	}
	return row, payload, nil
}

// lookupByState resolves the state a provider echoed back to its
// attempt. A missing or expired attempt is ErrAttemptNotFound.
func (s *Service) lookupByState(ctx context.Context, state string) (db.McpOauthAttempt, *AttemptPayload, error) {
	row, payload, err := s.readAttempt(ctx, "read attempt by state",
		func(queries *db.Queries) (db.McpOauthAttempt, error) {
			return queries.GetMcpOAuthAttemptByState(ctx, digest(state))
		})
	if err != nil {
		return db.McpOauthAttempt{}, nil, err
	}
	if !live(row, s.nowMicros()) {
		return db.McpOauthAttempt{}, nil, ErrAttemptNotFound
	}
	return row, payload, nil
}

// readAttempt reads one attempt — its row and its sealed payload — in a
// single transaction, so a concurrent completion, discard or sweep cannot
// land between the two reads: the caller sees the attempt whole, as of
// one snapshot, or not at all. what names the row read in the error it
// wraps.
func (s *Service) readAttempt(ctx context.Context, what string, load func(*db.Queries) (db.McpOauthAttempt, error)) (db.McpOauthAttempt, *AttemptPayload, error) {
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return db.McpOauthAttempt{}, nil, fmt.Errorf("begin attempt read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	row, err := load(queries)
	if errors.Is(err, sql.ErrNoRows) {
		return db.McpOauthAttempt{}, nil, ErrAttemptNotFound
	}
	if err != nil {
		return db.McpOauthAttempt{}, nil, fmt.Errorf("%s: %w", what, err)
	}
	payload, err := s.unsealThrough(ctx, queries, row.ID)
	if err != nil {
		return db.McpOauthAttempt{}, nil, err
	}
	return row, payload, nil
}

// unsealThrough opens the attempt's sealed payload through the caller's
// transaction: the snapshot its row was read in. A row without its
// payload is an attempt that cannot be used, and reads as absent.
func (s *Service) unsealThrough(ctx context.Context, queries *db.Queries, id string) (*AttemptPayload, error) {
	blob, _, err := s.vault.GetThrough(ctx, queries, vault.NameRuntime, attemptEntryPrefix+id)
	if errors.Is(err, vault.ErrNotFound) {
		return nil, ErrAttemptNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("unseal attempt: %w", err)
	}
	var payload AttemptPayload
	if err := json.Unmarshal(blob, &payload); err != nil {
		return nil, fmt.Errorf("decode attempt: %w", err)
	}
	return &payload, nil
}

// MatchesBinding reports whether the browser-binding cookie value is
// the one this attempt was bound to.
func (p *AttemptPayload) MatchesBinding(cookieValue string) bool {
	return cookieValue != "" &&
		subtle.ConstantTimeCompare([]byte(digest(cookieValue)), []byte(p.BindingDigest)) == 1
}

// activate completes an advanced client setup: setup -> ready, with the
// supplied client sealed, in one fenced transition.
func (s *Service) activate(ctx context.Context, id string, payload *AttemptPayload) error {
	return s.transition(ctx, id, func(queries *db.Queries, now int64) (int64, error) {
		return queries.ActivateMcpOAuthAttempt(ctx, db.ActivateMcpOAuthAttemptParams{ID: id, Now: now})
	}, payload)
}

// claim is the single-use transition ready -> claimed: exactly one
// caller wins, and an expired or already-claimed attempt never does.
func (s *Service) claim(ctx context.Context, id string) error {
	return s.transition(ctx, id, func(queries *db.Queries, now int64) (int64, error) {
		return queries.ClaimMcpOAuthAttempt(ctx, db.ClaimMcpOAuthAttemptParams{ID: id, Now: now})
	}, nil)
}

// transition runs one fenced lifecycle UPDATE, optionally re-sealing the
// payload beside it.
func (s *Service) transition(ctx context.Context, id string, update func(queries *db.Queries, now int64) (int64, error), payload *AttemptPayload) error {
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin attempt transition: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	n, err := update(queries, s.nowMicros())
	if err != nil {
		return fmt.Errorf("advance attempt: %w", err)
	}
	if n == 0 {
		return ErrAttemptState
	}
	if payload != nil {
		blob, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		if err := s.vault.PutThrough(ctx, queries, vault.NameRuntime,
			attemptEntryPrefix+id, attemptKind, blob, nil); err != nil {
			return fmt.Errorf("seal attempt: %w", err)
		}
	}
	return tx.Commit()
}

// Discard ends an attempt after a terminal outcome; the row goes and
// the payload trigger removes the sealed material with it.
func (s *Service) discard(ctx context.Context, id string) error {
	if _, err := s.queries.DeleteMcpOAuthAttempt(ctx, id); err != nil {
		return fmt.Errorf("discard attempt: %w", err)
	}
	return nil
}

// discardReady ends an attempt only while it is ready: the pre-claim
// failures. A claimed attempt belongs to an in-flight callback whose
// fence must still find it.
func (s *Service) discardReady(ctx context.Context, id string) error {
	if _, err := s.queries.DeleteReadyMcpOAuthAttempt(ctx, id); err != nil {
		return fmt.Errorf("discard attempt: %w", err)
	}
	return nil
}

// sweep removes expired attempts opportunistically; it never fails a
// sign-in.
func (s *Service) sweep(ctx context.Context) {
	_, _ = s.queries.DeleteExpiredMcpOAuthAttempts(ctx, s.nowMicros())
}
