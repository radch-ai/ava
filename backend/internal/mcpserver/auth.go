package mcpserver

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/security"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// Managed OAuth grants meet the catalog here. The grant itself lives in
// mcpauth (sealed at runtime/mcp-oauth/{server-id}); this package only
// resolves it into a connection config and commits a credential-owner
// change atomically with the catalog generation it was verified under.

// GrantResolver resolves the managed OAuth grant bound to a server row:
// no source for a manual row; for an oauth row, the live source shared
// by its credential generation, which must still bind to the row. A
// resolution error leaves the server unconnectable — never silently
// manual. RemoveThrough and Retire end a grant when its row leaves
// oauth mode or is deleted.
type GrantResolver interface {
	Resolve(ctx context.Context, row db.McpServer) (mcp.TokenSource, *security.SecretSet, error)
	// RemoveThrough deletes the server's grant inside the caller's open
	// transaction; a missing grant is not an error.
	RemoveThrough(ctx context.Context, queries *db.Queries, serverID string) error
	// Retire stops the server's live source for good.
	Retire(serverID string)
}

// Lock takes the server's publication lock and returns its release.
// An edit's or deletion's commit section holds it, so a verified
// credential cutover and a settings change can never interleave; the
// publication calls made while holding it are the ...Held variants.
func Lock(serverID string) func() { return pubLocks.Lock(serverID) }

// AuthCutover is a credential-owner change committed with the row it
// was verified against: the row's auth columns move from the expected
// state to the new one, fenced — the write affects no row once the
// stored state moved on — and Write stores the sealed blobs (the
// managed grant, the static headers) inside the same transaction.
type AuthCutover struct {
	Mode       string // mcp.AuthModeManual or mcp.AuthModeOAuth
	Generation string // required for oauth, empty for manual
	HeaderKeys string // the row's header_keys after the change
	// Expect is the stored state the caller verified against.
	ExpectMode       string
	ExpectGeneration string
	ExpectEndpoint   string // the row's url; "" for a stdio row
	// Write applies what else the change implies, inside the same
	// transaction and after the expectation check: the sealed blobs
	// (the managed grant, the static headers), and for an edit the
	// row's other columns.
	Write func(ctx context.Context, queries *db.Queries) error
}

// apply performs the cutover through the caller's open transaction.
func (c *AuthCutover) apply(ctx context.Context, queries *db.Queries, serverID string) error {
	row, err := queries.GetMcpServer(ctx, serverID)
	if err != nil {
		return fmt.Errorf("re-read server %q for auth cutover: %w", serverID, err)
	}
	if row.AuthMode != c.ExpectMode || row.OauthGeneration != c.ExpectGeneration ||
		row.Url.String != c.ExpectEndpoint || row.Url.Valid != (c.ExpectEndpoint != "") {
		return errStaleGeneration{serverID: serverID, reason: "configuration changed before the credential cutover"}
	}
	n, err := queries.SetMcpServerAuth(ctx, db.SetMcpServerAuthParams{
		AuthMode:              c.Mode,
		OauthGeneration:       c.Generation,
		HeaderKeys:            c.HeaderKeys,
		ID:                    serverID,
		ExpectAuthMode:        c.ExpectMode,
		ExpectOauthGeneration: c.ExpectGeneration,
	})
	if err != nil {
		return fmt.Errorf("set auth for %q: %w", serverID, err)
	}
	if n == 0 {
		return errStaleGeneration{serverID: serverID, reason: "credentials changed before the cutover"}
	}
	if c.Write != nil {
		if err := c.Write(ctx, queries); err != nil {
			return fmt.Errorf("store credentials for %q: %w", serverID, err)
		}
	}
	return nil
}

// Commit is one server's atomic change under its publication lock.
type Commit struct {
	// Before writes the row inside the transaction — the insert of a
	// first installation or an edit's whole-config replace — ahead of
	// every fence read. Nil leaves the row as stored.
	Before func(ctx context.Context, queries *db.Queries) error
	// Auth moves the row's credential owner; nil leaves it unchanged.
	Auth *AuthCutover
	// Client is the verified connection whose staged listing publishes
	// with the change; nil commits the configuration alone (a disabled
	// server keeps its stored listing and gets no live client).
	Client *mcp.Client
	// EnableNewTools applies to a first installation only.
	EnableNewTools bool
}

// CommitVerifiedHeld commits one server's verified change for a caller
// that already holds the server's publication lock (Lock): an edit's
// commit section. The row write, the credential-owner cutover and the
// catalog generation commit in one transaction, and only a committed
// generation installs the client. Any failure leaves the stored state,
// the sealed blobs and the live client untouched; the caller still owns
// the client and must close it.
func CommitVerifiedHeld(ctx context.Context, sqlDB *sql.DB, vaultStore *vault.Store, manager *mcp.Manager, serverID string, commit Commit) ([]mcp.ListedTool, error) {
	if commit.Client == nil {
		return nil, commitConfig(ctx, sqlDB, serverID, commit)
	}
	listed, err := publishStaged(ctx, sqlDB, vaultStore, serverID, commit.Client, commit.EnableNewTools,
		listingCommit{before: commit.Before, auth: commit.Auth})
	if err != nil {
		return nil, err
	}
	manager.Replace(commit.Client.Config(), commit.Client)
	return listed, nil
}

// commitConfig commits a change without a client: the row write and the
// cutover, fenced on the state the caller verified against.
func commitConfig(ctx context.Context, sqlDB *sql.DB, serverID string, commit Commit) error {
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin config commit: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	if commit.Before != nil {
		if err := commit.Before(ctx, queries); err != nil {
			return err
		}
	}
	if commit.Auth != nil {
		if err := commit.Auth.apply(ctx, queries, serverID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
