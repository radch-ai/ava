package backend_test

// An installed OAuth grant serves a permitted agent's tool call and
// survives a restart: boot resolves the sealed credential, the
// connection carries it, the turn's redaction knows it, and the server
// switch still gates it. The grant is a real one — exchanged against
// the controlled provider — sealed the way a completed sign-in leaves
// it; boot and turn resolution are the production wiring.

import (
	"context"
	"database/sql"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/oauth2"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpauth"
	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/oauthtest"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// sealOAuthGrant exchanges a grant against the fixtures and seals it for
// serverID under generation: the durable state a completed sign-in
// leaves behind.
func sealOAuthGrant(t *testing.T, sqlDB *sql.DB, as *oauthtest.Server, resource *mcptest.Server, serverID, generation string) *mcpauth.Credential {
	t.Helper()
	ctx := context.Background()
	const callback = "http://127.0.0.1:8080/api/mcp/oauth/callback"
	md, err := mcpauth.FetchServerMetadata(ctx, as.URL, as.Client())
	if err != nil {
		t.Fatalf("provider metadata: %v", err)
	}
	client, err := mcpauth.RegisterClient(ctx, md, callback, "native", as.Client())
	if err != nil {
		t.Fatalf("client registration: %v", err)
	}
	info, err := mcpauth.DiscoverResource(ctx, resource.URL, mcp.ProbeClient(resource.URL, true, true))
	if err != nil {
		t.Fatalf("resource discovery: %v", err)
	}
	state, err := mcpauth.NewState()
	if err != nil {
		t.Fatal(err)
	}
	verifier := oauth2.GenerateVerifier()
	authorize := mcpauth.AuthorizeURL(md, client.ClientID, callback, state, verifier, info.Resource, info.Scopes())
	code, err := url.Parse(as.Consent(t, authorize))
	if err != nil {
		t.Fatal(err)
	}
	grant, err := mcpauth.ExchangeCode(ctx, md, client, code.Query().Get("code"), verifier, callback, info.Resource, as.Client())
	if err != nil {
		t.Fatalf("code exchange: %v", err)
	}
	cred := &mcpauth.Credential{
		ServerID: serverID, Generation: generation, Resource: info.Resource, Endpoint: resource.URL,
		Issuer: md.Issuer, TokenEndpoint: md.TokenEndpoint, Client: *client,
		AccessToken: grant.AccessToken, TokenType: grant.TokenType, RefreshToken: grant.RefreshToken, Scope: grant.Scope,
	}
	master, err := vault.NewMasterAEAD(testMasterKey)
	if err != nil {
		t.Fatal(err)
	}
	store, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	if n, err := queries.SetMcpServerAuth(ctx, db.SetMcpServerAuthParams{
		AuthMode: mcp.AuthModeOAuth, OauthGeneration: generation, HeaderKeys: "[]",
		ID: serverID, ExpectAuthMode: mcp.AuthModeManual,
		ExpectUrl: sql.NullString{String: resource.URL, Valid: true},
	}); err != nil || n != 1 {
		t.Fatalf("set auth: rows=%d err=%v", n, err)
	}
	if err := mcpauth.NewGrantStore(sqlDB, store, mcpauth.GrantOptions{}).SealThrough(ctx, queries, cred); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return cred
}

// runHelperEcho resolves the agent's tools and invokes the helper's
// echo tool, returning its output.
func runHelperEcho(t *testing.T, svc *backend.RunService, agentID, serverID string) (string, *backend.Scrubber) {
	t.Helper()
	resolved, err := svc.AgentTools(context.Background(), agentID, "user", false)
	if err != nil {
		t.Fatalf("agent tools: %v", err)
	}
	for i, info := range resolved.Infos {
		if info.Name == mcp.ToolName("Helper", "echo") {
			out, err := resolved.Impls[i].InvokableRun(context.Background(), `{"text":"oauth round"}`)
			if err != nil {
				t.Fatalf("echo through the stored grant: %v", err)
			}
			return out, resolved.Scrubber
		}
	}
	t.Fatal("helper:echo is not in the agent's turn set")
	return "", nil
}

func TestMcpOAuthGrantServesAgentToolsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	sqlDB := testdb.Open(t, false)
	queries := db.New(sqlDB)
	testdb.SeedAgent(t, sqlDB, db.CreateAgentParams{ID: "research", Name: "Research", Icon: "globe"})
	as := oauthtest.Start(t)
	resource := mcptest.Start(t, mcptest.WithOAuth(as.URL, as.IsValidAccessToken))
	helperID := testdb.SeedMcpServer(t, sqlDB, "Helper", resource.URL)
	cred := sealOAuthGrant(t, sqlDB, as, resource, helperID, "gen-1")

	// Boot discovers the protected server through the sealed grant.
	svc := bootBackend(t, sqlDB)
	if _, err := queries.GetTool(ctx, mcp.CatalogID(helperID, "echo")); err != nil {
		t.Fatalf("boot did not publish the protected server's tools: %v", err)
	}
	for _, id := range []string{mcp.CatalogID(helperID, "echo")} {
		if _, err := queries.ToggleToolEnabled(ctx, db.ToggleToolEnabledParams{Enabled: 1, ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := queries.SetAgentMcpEnabled(ctx, db.SetAgentMcpEnabledParams{
		AgentID: "research", ServerID: helperID, Enabled: 1,
	}); err != nil {
		t.Fatal(err)
	}
	out, scrubber := runHelperEcho(t, svc, "research", helperID)
	if out != "oauth round" {
		t.Fatalf("echo = %q through the stored grant", out)
	}
	if got, _ := scrubber.ScrubString("Bearer " + cred.AccessToken); strings.Contains(got, cred.AccessToken) {
		t.Fatal("the turn's redaction does not know the live grant")
	}

	// A restart loses nothing: boot serves the sealed credential again.
	svc.CloseTools()
	svc = bootBackend(t, sqlDB)
	if out, _ := runHelperEcho(t, svc, "research", helperID); out != "oauth round" {
		t.Fatalf("echo after restart = %q", out)
	}

	// The server switch still gates the tools.
	svc.CloseTools()
	if _, err := queries.ToggleMcpServerEnabled(ctx, db.ToggleMcpServerEnabledParams{Enabled: 0, ID: helperID}); err != nil {
		t.Fatal(err)
	}
	svc = bootBackend(t, sqlDB)
	resolved, err := svc.AgentTools(ctx, "research", "user", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, info := range resolved.Infos {
		if info.Name == mcp.ToolName("Helper", "echo") {
			t.Fatal("a disabled server's tool entered the turn set")
		}
	}

	// Without the grant the protected server refuses the connection:
	// the token, not the row, is what unlocked it.
	svc.CloseTools()
	if _, err := queries.ToggleMcpServerEnabled(ctx, db.ToggleMcpServerEnabledParams{Enabled: 1, ID: helperID}); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec(`UPDATE mcp_servers SET auth_mode = 'manual', oauth_generation = '' WHERE id = ?`, helperID); err != nil {
		t.Fatal(err)
	}
	bootBackend(t, sqlDB)
	row, err := queries.GetMcpServer(ctx, helperID)
	if err != nil || !row.LastError.Valid {
		t.Fatalf("a manual row connected to the protected server: %+v %v", row, err)
	}
}
