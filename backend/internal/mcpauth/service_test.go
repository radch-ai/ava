package mcpauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/auth"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/oauthtest"
	"github.com/radch-ai/ava/backend/internal/security"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// The sign-in flow end to end against controlled fixtures: a real TLS
// authorization server and a Bearer-protected MCP server, over the real
// store, vault and session store. The API layer's commit is exercised
// in the mcpservers tests; here the attempt lifecycle and the exchange
// are what matters.

const testOrigin = "http://127.0.0.1:8080"

// testCallback is the browser callback the fixture page would use.
var testCallback = mustBrowserCallback(testOrigin, "127.0.0.1:8080")

// mustBrowserCallback builds a callback target a test can share.
func mustBrowserCallback(origin, host string) CallbackTarget {
	target, err := NewBrowserCallback(origin, host)
	if err != nil {
		panic(err)
	}
	return target
}

// fakeCatalog answers one catalog entry whose install template points
// at the protected MCP fixture; title is the entry's display title
// (empty = the registry name names the install).
type fakeCatalog struct{ url, title string }

func (f fakeCatalog) Metadata(_ context.Context, name string) (apitypes.CatalogServerDetail, error) {
	return apitypes.CatalogServerDetail{Name: name, Title: f.title}, nil
}

func (f fakeCatalog) Install(_ context.Context, name string) (apitypes.CatalogInstallTemplate, error) {
	return apitypes.CatalogInstallTemplate{
		Name: name, InstallName: f.title, Transports: []string{"http"},
		Remote: &apitypes.CatalogRemoteInstall{URL: f.url},
	}, nil
}

// fixture is one store, one authorization server and one protected MCP
// server, with injectable protocol clients and clock.
type fixture struct {
	t        *testing.T
	ctx      context.Context
	sqlDB    *sql.DB
	queries  *db.Queries
	store    *vault.Store
	sessions auth.Sessions
	as       *oauthtest.Server
	mcp      *mcptest.Server
	grants   *GrantStore
	clock    *fakeClock
	session  string
}

func newFixture(t *testing.T, asOpts ...oauthtest.Option) *fixture {
	t.Helper()
	ctx := context.Background()
	sqlDB := testdb.Open(t, false)
	queries := db.New(sqlDB)
	master, err := vault.NewMasterAEAD(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	store, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatal(err)
	}
	sessions := auth.NewVaultSessions(store)
	as := oauthtest.Start(t, asOpts...)
	mcpFixture := mcptest.Start(t, mcptest.WithOAuth(as.URL, as.IsValidAccessToken))
	clock := newFakeClock()
	client := func(string, bool) (*http.Client, error) { return as.Client(), nil }
	f := &fixture{
		t: t, ctx: ctx, sqlDB: sqlDB, queries: queries, store: store, sessions: sessions,
		as: as, mcp: mcpFixture, clock: clock,
		grants: NewGrantStore(sqlDB, store, GrantOptions{Client: client, Now: clock.Now}),
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	f.session = base64.RawURLEncoding.EncodeToString(raw[:])
	if err := sessions.Create(ctx, f.session, nil); err != nil {
		t.Fatal(err)
	}
	return f
}

// attemptCount counts the pending sign-in attempts in the fixture.
func (f *fixture) attemptCount() int {
	f.t.Helper()
	var n int
	if err := f.sqlDB.QueryRow(`SELECT COUNT(*) FROM mcp_oauth_attempts`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// service builds the sign-in service over the fixture; mutate adjusts
// the configuration for one test.
func (f *fixture) service(mutate func(*Config)) *Service {
	f.t.Helper()
	cfg := Config{
		Sessions: f.sessions, Catalog: fakeCatalog{url: f.mcp.URL, title: "Fixture Remote"}, Grants: f.grants,
		Client:           func(string, bool) (*http.Client, error) { return f.as.Client(), nil },
		NewInstallPolicy: func(string) (bool, bool) { return true, true },
		Now:              f.clock.Now,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return NewService(f.sqlDB, f.queries, f.store, cfg)
}

// consent drives the provider's consent screen and returns the
// callback location it sends the browser to.
func (f *fixture) consent(authorizeURL string) *url.URL {
	f.t.Helper()
	loc, err := url.Parse(f.as.Consent(f.t, authorizeURL))
	if err != nil {
		f.t.Fatal(err)
	}
	return loc
}

// seedServer inserts an installed HTTP server pointing at the protected
// fixture, with the loopback approvals it needs, and returns its id.
func (f *fixture) seedServer(name string) string {
	f.t.Helper()
	return testdb.SeedMcpServer(f.t, f.sqlDB, name, f.mcp.URL)
}

// install commits a credential the way the API layer does: the row's
// auth moves to the credential's generation and the grant is sealed,
// in one transaction.
func (f *fixture) install(cred *Credential, expectMode, expectGeneration string) {
	f.t.Helper()
	tx, err := f.sqlDB.BeginTx(f.ctx, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := db.New(tx)
	n, err := queries.SetMcpServerAuth(f.ctx, db.SetMcpServerAuthParams{
		AuthMode: mcp.AuthModeOAuth, OauthGeneration: cred.Generation, HeaderKeys: "[]",
		ID: cred.ServerID, ExpectAuthMode: expectMode, ExpectOauthGeneration: expectGeneration,
		ExpectUrl: sql.NullString{String: f.mcp.URL, Valid: true},
	})
	if err != nil || n != 1 {
		f.t.Fatalf("set auth: rows=%d err=%v", n, err)
	}
	if err := f.grants.SealThrough(f.ctx, queries, cred); err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
}

// blankCatalog is a catalog entry whose title has no ASCII letter or
// digit: a name the server name rule refuses.
type blankCatalog struct{}

func (blankCatalog) Metadata(context.Context, string) (apitypes.CatalogServerDetail, error) {
	return apitypes.CatalogServerDetail{}, nil
}

func (blankCatalog) Install(context.Context, string) (apitypes.CatalogInstallTemplate, error) {
	return apitypes.CatalogInstallTemplate{
		InstallName: "•••",
		Remote:      &apitypes.CatalogRemoteInstall{URL: "https://mcp.example/mcp"},
	}, nil
}

// A catalog name that breaks the server name rule is refused before any
// sign-in work, the way manual creation refuses it.
func TestPrepareRefusesANameThatBreaksTheRule(t *testing.T) {
	f := newFixture(t)
	svc := f.service(func(c *Config) { c.Catalog = blankCatalog{} })
	var invalid *InvalidName
	_, err := svc.Prepare(f.ctx, f.session, testCallback, "---", "", "/plugins/catalog")
	if !errors.As(err, &invalid) || invalid.Problem != "Server name must contain a letter or digit" {
		t.Fatalf("Prepare with a letterless title = %v, want InvalidName", err)
	}
	if reqs := f.as.Requests(); len(reqs) != 0 {
		t.Fatalf("a refused name contacted the provider: %+v", reqs)
	}
}

// A catalog entry's own name is the install name, as given: punctuation
// and slashes included.
func TestPrepareUsesTheCatalogNameAsGiven(t *testing.T) {
	f := newFixture(t)
	svc := f.service(func(c *Config) {
		c.Catalog = fakeCatalog{url: f.mcp.URL, title: "Stripe (EU) / v2"}
	})
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if prep.Target.Name != "Stripe (EU) / v2" || prep.Target.ToolPrefix != "Stripe_EU_v2" {
		t.Fatalf("target = %+v; want the catalog name as given", prep.Target)
	}
}

// An entry with no title installs under its registry name.
func TestPrepareFallsBackToTheRegistryName(t *testing.T) {
	f := newFixture(t)
	svc := f.service(func(c *Config) { c.Catalog = fakeCatalog{url: f.mcp.URL} })
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if prep.Target.Name != "io.github.x/remote" || prep.Target.ToolPrefix != "io_github_x_remote" {
		t.Fatalf("target = %+v; want the registry name", prep.Target)
	}
}

// A taken prefix is refused before any sign-in work: no provider
// registration, no attempt.
func TestPrepareRefusesATakenPrefix(t *testing.T) {
	f := newFixture(t)
	testdb.SeedMcpServer(f.t, f.sqlDB, "Fixture.Remote", f.mcp.URL)
	svc := f.service(nil)
	var conflict *PrefixConflict
	_, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if !errors.As(err, &conflict) || conflict.Prefix != "Fixture_Remote" {
		t.Fatalf("prepare beside a taken prefix = %v, want PrefixConflict", err)
	}
	if reqs := f.as.Requests(); len(reqs) != 0 {
		t.Fatalf("a refused prefix contacted the provider: %+v", reqs)
	}
	if f.attemptCount() != 0 || f.mcp.Calls() != 0 {
		t.Fatalf("a refused prefix left attempts %d or contacted the server %d",
			f.attemptCount(), f.mcp.Calls())
	}
}

// A draft is checked like any install: the name rule and the prefix
// check run before any provider contact.
func TestPrepareDraftRefusesATakenPrefix(t *testing.T) {
	f := newFixture(t)
	testdb.SeedMcpServer(f.t, f.sqlDB, "Fixture.Remote", f.mcp.URL)
	svc := f.service(nil)
	var conflict *PrefixConflict
	_, err := svc.PrepareDraft(f.ctx, f.session, testCallback, Draft{
		ID: "8c1e4f8e-1f3a-4b3e-9f0e-2b6f4a6d1c11", Name: "Fixture Remote",
		Endpoint: f.mcp.URL, AllowPrivateNetwork: true, AllowPlaintext: true,
	}, "/plugins/catalog")
	if !errors.As(err, &conflict) || conflict.Prefix != "Fixture_Remote" {
		t.Fatalf("draft beside a taken prefix = %v, want PrefixConflict", err)
	}
	if reqs := f.as.Requests(); len(reqs) != 0 {
		t.Fatalf("a refused draft prefix contacted the provider: %+v", reqs)
	}
	if f.attemptCount() != 0 || f.mcp.Calls() != 0 {
		t.Fatalf("a refused draft prefix left attempts %d or contacted the server %d",
			f.attemptCount(), f.mcp.Calls())
	}
}

func TestPrepareDraftAppliesTheNameRule(t *testing.T) {
	f := newFixture(t)
	svc := f.service(nil)
	var invalid *InvalidName
	_, err := svc.PrepareDraft(f.ctx, f.session, testCallback, Draft{
		ID: "8c1e4f8e-1f3a-4b3e-9f0e-2b6f4a6d1c11", Name: "---",
		Endpoint: f.mcp.URL,
	}, "/plugins/catalog")
	if !errors.As(err, &invalid) || invalid.Problem != "Server name must contain a letter or digit" {
		t.Fatalf("draft with a letterless name = %v, want InvalidName", err)
	}
	if reqs := f.as.Requests(); len(reqs) != 0 {
		t.Fatalf("a refused draft name contacted the provider: %+v", reqs)
	}
}

// A draft naming a catalog entry carries that entry's display snapshot
// into the attempt row, which records the draft kind.
func TestPrepareDraftResolvesTheCatalogSnapshot(t *testing.T) {
	f := newFixture(t)
	svc := f.service(func(c *Config) {
		c.Catalog = fakeCatalog{url: f.mcp.URL, title: "Ctx7"}
	})
	prep, err := svc.PrepareDraft(f.ctx, f.session, testCallback, Draft{
		ID: "8c1e4f8e-1f3a-4b3e-9f0e-2b6f4a6d1c11", Name: "Draft Helper",
		CatalogName: "io.github.x/context7", Endpoint: f.mcp.URL,
		AllowPrivateNetwork: true, AllowPlaintext: true,
	}, "/plugins/catalog")
	if err != nil {
		t.Fatalf("prepare draft: %v", err)
	}
	if prep.Target.Kind != TargetDraft || prep.Target.Name != "Draft Helper" ||
		prep.Target.ToolPrefix != "Draft_Helper" ||
		prep.Target.Detail == nil || prep.Target.Detail.Title != "Ctx7" {
		t.Fatalf("draft target = %+v", prep.Target)
	}
	var kind string
	if err := f.sqlDB.QueryRow(`SELECT target_kind FROM mcp_oauth_attempts WHERE id = ?`,
		prep.AttemptID).Scan(&kind); err != nil {
		t.Fatalf("read attempt: %v", err)
	}
	if kind != "draft" {
		t.Fatalf("attempt kind = %q, want draft", kind)
	}
}

// A sign-in that cannot be trusted to return anywhere is refused before
// any provider or server is contacted.
func TestPrepareRefusesBeforeAnyProviderContact(t *testing.T) {
	f := newFixture(t)
	svc := f.service(nil)
	if _, err := svc.Prepare(f.ctx, f.session, CallbackTarget{}, "io.github.x/remote", "", "/plugins/catalog"); !errors.Is(err, ErrNoCallback) {
		t.Fatalf("zero callback = %v, want ErrNoCallback", err)
	}
	cases := []struct {
		name, catalog, server, returnTo string
		want                            error
	}{
		{"no target", "", "", "/plugins/catalog", ErrNoTarget},
		{"two targets", "io.github.x/remote", "helper", "/plugins/catalog", ErrNoTarget},
		{"open return", "io.github.x/remote", "", "https://evil.example/", ErrReturnTo},
		{"unknown server", "", "missing", "/plugins/catalog", ErrTargetNotFound},
	}
	for _, tc := range cases {
		_, err := svc.Prepare(f.ctx, f.session, testCallback, tc.catalog, tc.server, tc.returnTo)
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
	if len(f.as.Requests()) != 0 || f.mcp.Calls() != 0 {
		t.Fatalf("a refused sign-in contacted the provider (%d requests) or the server (%d calls)", len(f.as.Requests()), f.mcp.Calls())
	}
}

// A catalog target: discovery, automatic client setup and the attempt
// record; then the single-use claim, the session fence and the exchange.
func TestCatalogTargetPreparesAndExchanges(t *testing.T) {
	f := newFixture(t)
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if prep.NeedsClient || prep.AuthorizeURL == "" || prep.Issuer != f.as.URL {
		t.Fatalf("preparation = %+v; want an authorization URL for the fixture issuer", prep)
	}
	if prep.Target.Name != "Fixture Remote" || prep.Target.ToolPrefix != "Fixture_Remote" ||
		prep.Target.Endpoint != f.mcp.URL {
		t.Fatalf("target = %+v", prep.Target)
	}
	if len(f.as.Clients()) != 1 {
		t.Fatalf("dynamic registrations = %d, want 1", len(f.as.Clients()))
	}
	if reg := f.as.Requests()[0]; reg.Path != "/register" || reg.ApplicationType != "native" {
		t.Fatalf("registration request = %+v; want a native application at /register", reg)
	}
	if rows, err := f.queries.ListMcpServers(f.ctx); err != nil || len(rows) != 0 {
		t.Fatalf("prepare installed %d servers (err %v)", len(rows), err)
	}
	row, err := f.queries.GetMcpOAuthAttempt(f.ctx, prep.AttemptID)
	if err != nil || row.State != AttemptReady {
		t.Fatalf("attempt row = %+v, %v; want ready", row, err)
	}

	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !cb.Payload.MatchesBinding(prep.Binding) || cb.Payload.MatchesBinding("other") || cb.Payload.MatchesBinding("") {
		t.Fatal("browser binding does not discriminate the attempt's own cookie")
	}
	if err := svc.Fence(f.ctx, db.New(f.sqlDB), cb); !errors.Is(err, ErrAttemptState) {
		t.Fatalf("fence before the claim = %v, want ErrAttemptState", err)
	}
	if err := svc.Claim(f.ctx, cb); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := svc.Claim(f.ctx, cb); !errors.Is(err, ErrAttemptState) {
		t.Fatalf("second claim = %v, want ErrAttemptState", err)
	}
	if err := svc.Fence(f.ctx, db.New(f.sqlDB), cb); err != nil {
		t.Fatalf("fence after the claim: %v", err)
	}
	if err := f.sessions.Revoke(f.ctx, f.session); err != nil {
		t.Fatal(err)
	}
	if err := svc.Fence(f.ctx, db.New(f.sqlDB), cb); !errors.Is(err, ErrSessionLost) {
		t.Fatalf("fence after logout = %v, want ErrSessionLost", err)
	}
	if err := svc.VerifySession(f.ctx, cb); !errors.Is(err, ErrSessionLost) {
		t.Fatalf("session check after logout = %v, want ErrSessionLost", err)
	}

	// The exchange itself: a fresh session and attempt, consented.
	f.session = newSession(f)
	prep, err = svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	cb, err = svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatal(err)
	}
	loc := f.consent(prep.AuthorizeURL)
	cred, err := svc.Exchange(f.ctx, cb, loc.Query().Get("code"), loc.Query().Get("iss"))
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if _, err := uuid.Parse(cred.ServerID); err != nil || cred.Generation == "" || !f.as.IsValidAccessToken(cred.AccessToken) {
		t.Fatalf("credential = %+v; want a usable grant for the new server", redacted(cred))
	}
	if cred.RefreshToken == "" || cred.TokenEndpoint == "" || cred.Issuer != f.as.URL {
		t.Fatalf("credential lacks its binding or refresh token: %+v", redacted(cred))
	}
	var exchange *oauthtest.Request
	for _, r := range f.as.Requests() {
		if r.GrantType == "authorization_code" {
			exchange = &r
		}
	}
	if exchange == nil || !exchange.HasCodeVerifier || exchange.Resource != f.mcp.URL {
		t.Fatalf("code exchange request = %+v; want the PKCE verifier and the resource", exchange)
	}
}

// A server may issue a public PKCE client for a secret-method request
// (GitLab does): prepare, consent and exchange must all use the issued
// method, and the token request must carry no secret.
func TestCatalogTargetExchangesWithAServerIssuedPublicClient(t *testing.T) {
	f := newFixture(t,
		oauthtest.WithIssuedAuthMethod("none"),
		oauthtest.WithMetadataVariant(func(doc map[string]any) {
			doc["token_endpoint_auth_methods_supported"] = []any{"client_secret_basic", "client_secret_post"}
		}),
	)
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if prep.NeedsClient || prep.AuthorizeURL == "" {
		t.Fatalf("preparation = %+v; want the provider's authorization URL", prep)
	}
	clients := f.as.Clients()
	if len(clients) != 1 || clients[0].TokenEndpointAuthMethod != "none" {
		t.Fatalf("clients = %+v; want the public client the provider issued", clients)
	}
	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if err := svc.Claim(f.ctx, cb); err != nil {
		t.Fatalf("claim: %v", err)
	}
	loc := f.consent(prep.AuthorizeURL)
	cred, err := svc.Exchange(f.ctx, cb, loc.Query().Get("code"), loc.Query().Get("iss"))
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if !f.as.IsValidAccessToken(cred.AccessToken) {
		t.Fatal("credential is not a usable grant")
	}
	var exchange *oauthtest.Request
	for _, r := range f.as.Requests() {
		if r.GrantType == "authorization_code" {
			exchange = &r
		}
	}
	if exchange == nil || exchange.HasClientSecret {
		t.Fatalf("code exchange request = %+v; want no client secret", exchange)
	}
}

// redacted renders a credential without its secret values, for
// failure messages.
func redacted(c *Credential) Credential {
	out := *c
	out.AccessToken, out.RefreshToken = "<elided>", "<elided>"
	out.Client.ClientSecret = "<elided>"
	return out
}

// newSession mints and stores a session for the fixture.
func newSession(f *fixture) string {
	f.t.Helper()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		f.t.Fatal(err)
	}
	id := base64.RawURLEncoding.EncodeToString(raw[:])
	if err := f.sessions.Create(f.ctx, id, nil); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// The authorization response must name the bound issuer when the
// provider advertises it, and must never name another one.
func TestExchangeRejectsIssuerMismatch(t *testing.T) {
	f := newFixture(t)
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatal(err)
	}
	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatal(err)
	}
	code := f.consent(prep.AuthorizeURL).Query().Get("code")
	if _, err := svc.Exchange(f.ctx, cb, code, "https://attacker.example"); !errors.Is(err, ErrIssuerMismatch) {
		t.Fatalf("foreign issuer = %v, want ErrIssuerMismatch", err)
	}
	if _, err := svc.Exchange(f.ctx, cb, code, ""); !errors.Is(err, ErrIssuer) {
		t.Fatalf("missing issuer = %v, want ErrIssuer", err)
	}
	if _, err := svc.Exchange(f.ctx, cb, "", f.as.URL); !errors.Is(err, ErrExchangeFailed) {
		t.Fatalf("missing code = %v, want ErrExchangeFailed", err)
	}
}

// A provider without registration needs advanced setup: prepare answers
// the callback to register, start seals the supplied client, and the
// attempt becomes ready exactly once, for its own session only.
func TestServerTargetAdvancedSetup(t *testing.T) {
	f := newFixture(t, oauthtest.WithoutRegistration(), oauthtest.WithStaticClient("app-1", "s3cr3t"))
	id := f.seedServer("helper")
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "", id, "/plugins/installed/mcp/"+id)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !prep.NeedsClient || prep.CallbackURL != testOrigin+"/api/mcp/oauth/callback" || prep.Issuer != f.as.URL {
		t.Fatalf("preparation = %+v; want advanced setup with the exact callback", prep)
	}
	row, _ := f.queries.GetMcpOAuthAttempt(f.ctx, prep.AttemptID)
	if row.State != AttemptSetup || !row.ServerID.Valid || row.ServerID.String != id {
		t.Fatalf("attempt row = %+v; want setup for the server", row)
	}
	if _, err := svc.Start(f.ctx, "another-session", testCallback, prep.AttemptID, "app-1", "s3cr3t"); !errors.Is(err, ErrAttemptNotFound) {
		t.Fatalf("start from another session = %v, want ErrAttemptNotFound", err)
	}
	if _, err := svc.Start(f.ctx, f.session, testCallback, prep.AttemptID, "", "s3cr3t"); !errors.Is(err, ErrClientSetup) {
		t.Fatalf("start without the required secret = %v, want ErrClientSetup", err)
	}
	started, err := svc.Start(f.ctx, f.session, testCallback, prep.AttemptID, "app-1", "s3cr3t")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	row, _ = f.queries.GetMcpOAuthAttempt(f.ctx, prep.AttemptID)
	if row.State != AttemptReady {
		t.Fatalf("attempt state after start = %q, want ready", row.State)
	}
	if _, err := svc.Start(f.ctx, f.session, testCallback, prep.AttemptID, "app-1", "s3cr3t"); !errors.Is(err, ErrAttemptState) {
		t.Fatalf("second start = %v, want ErrAttemptState", err)
	}
	for _, r := range f.as.Requests() {
		if r.Path == "/register" {
			t.Fatal("a provider without registration was asked to register")
		}
	}
	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatal(err)
	}
	code := f.consent(started.AuthorizeURL).Query().Get("code")
	cred, err := svc.Exchange(f.ctx, cb, code, f.as.URL)
	if err != nil {
		t.Fatalf("exchange with the supplied client: %v", err)
	}
	if cred.ServerID != id || cred.Client.ClientID != "app-1" {
		t.Fatalf("credential = %+v; want the supplied client for the server", redacted(cred))
	}
}

// A provider that answers dynamic registration with a refusal leaves
// automatic setup unavailable: the Connect opens the advanced dialog,
// and the sign-in completes with a client the user supplies.
func TestCatalogTargetRegistrationRefusalOffersSetup(t *testing.T) {
	f := newFixture(t, oauthtest.WithRegistrationRefused(), oauthtest.WithStaticClient("app-1", "s3cr3t"))
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !prep.NeedsClient || prep.AuthorizeURL != "" {
		t.Fatalf("preparation = %+v; want advanced setup after a refused registration", prep)
	}
	asked := false
	for _, r := range f.as.Requests() {
		if r.Path == "/register" {
			asked = true
		}
	}
	if !asked {
		t.Fatal("the advertised registration endpoint was never asked")
	}
	started, err := svc.Start(f.ctx, f.session, testCallback, prep.AttemptID, "app-1", "s3cr3t")
	if err != nil {
		t.Fatalf("start with the supplied client: %v", err)
	}
	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatal(err)
	}
	code := f.consent(started.AuthorizeURL).Query().Get("code")
	cred, err := svc.Exchange(f.ctx, cb, code, f.as.URL)
	if err != nil {
		t.Fatalf("exchange with the supplied client: %v", err)
	}
	if cred.Client.ClientID != "app-1" {
		t.Fatalf("credential = %+v; want the supplied client", redacted(cred))
	}
}

// An attempt lives exactly ten minutes from preparation, whoever asks.
func TestAttemptExpiresTenMinutesAfterPreparation(t *testing.T) {
	f := newFixture(t)
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(AttemptLifetime - time.Second)
	if _, err := svc.Resolve(f.ctx, prep.State); err != nil {
		t.Fatalf("attempt expired early: %v", err)
	}
	f.clock.Advance(2 * time.Second)
	if _, err := svc.Resolve(f.ctx, prep.State); !errors.Is(err, ErrAttemptNotFound) {
		t.Fatalf("attempt past its lifetime = %v, want ErrAttemptNotFound", err)
	}
	if _, _, err := svc.loadAttempt(f.ctx, prep.AttemptID, f.session); !errors.Is(err, ErrAttemptNotFound) {
		t.Fatalf("owned load past the lifetime = %v, want ErrAttemptNotFound", err)
	}
	svc.sweep(f.ctx)
	if _, err := f.queries.GetMcpOAuthAttempt(f.ctx, prep.AttemptID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("sweep left the expired attempt: %v", err)
	}
	if _, _, err := f.store.Get(f.ctx, vault.NameRuntime, attemptEntryPrefix+prep.AttemptID); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("expired attempt kept its sealed payload: %v", err)
	}
}

// A row whose sealed payload is gone reads as absent: the attempt cannot
// be used, and its answer is the not-found one, never a store fault.
func TestAttemptWithoutSealedPayloadIsNotFound(t *testing.T) {
	f := newFixture(t)
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.Delete(f.ctx, vault.NameRuntime, attemptEntryPrefix+prep.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Resolve(f.ctx, prep.State); !errors.Is(err, ErrAttemptNotFound) {
		t.Fatalf("resolve without a sealed payload = %v, want ErrAttemptNotFound", err)
	}
}

// A later sign-in for the same installed server reuses the client that
// the issuer already registered — the advanced dialog is not repeated
// while the callback stays the same.
func TestServerTargetReusesSavedClientForSameBinding(t *testing.T) {
	f := newFixture(t)
	id := f.seedServer("helper")
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "", id, "/plugins/catalog")
	if err != nil {
		t.Fatal(err)
	}
	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatal(err)
	}
	code := f.consent(prep.AuthorizeURL).Query().Get("code")
	cred, err := svc.Exchange(f.ctx, cb, code, f.as.URL)
	if err != nil {
		t.Fatal(err)
	}
	f.install(cred, mcp.AuthModeManual, "")
	stored, err := f.grants.Load(f.ctx, id)
	if err != nil {
		t.Fatalf("load the sealed grant: %v", err)
	}
	if stored.CallbackURL != testCallback.CallbackURL() || stored.ApplicationType != testCallback.ApplicationType() {
		t.Fatalf("sealed binding = %q %q; want the attempt's callback", stored.CallbackURL, stored.ApplicationType)
	}

	again, err := svc.Prepare(f.ctx, f.session, testCallback, "", id, "/plugins/catalog")
	if err != nil {
		t.Fatalf("second prepare: %v", err)
	}
	if again.NeedsClient || len(f.as.Clients()) != 1 {
		t.Fatalf("second sign-in registered again: clients=%d needsClient=%v", len(f.as.Clients()), again.NeedsClient)
	}

	// Another address is another registration: the saved client is
	// bound to its own callback and is never silently reused.
	other := mustBrowserCallback("http://localhost:8080", "localhost:8080")
	elsewhere, err := svc.Prepare(f.ctx, f.session, other, "", id, "/plugins/catalog")
	if err != nil {
		t.Fatalf("prepare at another address: %v", err)
	}
	if elsewhere.NeedsClient || len(f.as.Clients()) != 2 {
		t.Fatalf("sign-in at another address: clients=%d needsClient=%v; want a second registration",
			len(f.as.Clients()), elsewhere.NeedsClient)
	}
	if elsewhere.CallbackURL != other.CallbackURL() {
		t.Fatalf("other preparation callback = %q, want %q", elsewhere.CallbackURL, other.CallbackURL())
	}
}

// A setup attempt keeps the address it was prepared for: Start from
// another alias cannot retarget the supplied client.
func TestServerTargetStartBindsThePreparedAddress(t *testing.T) {
	f := newFixture(t, oauthtest.WithoutRegistration(), oauthtest.WithStaticClient("app-1", "s3cr3t"))
	id := f.seedServer("helper")
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "", id, "/plugins/installed/mcp/"+id)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	other := mustBrowserCallback("http://localhost:8080", "localhost:8080")
	if _, err := svc.Start(f.ctx, f.session, other, prep.AttemptID, "app-1", "s3cr3t"); !errors.Is(err, ErrAttemptBinding) {
		t.Fatalf("start from another address = %v, want ErrAttemptBinding", err)
	}
	row, err := f.queries.GetMcpOAuthAttempt(f.ctx, prep.AttemptID)
	if err != nil || row.State != AttemptSetup {
		t.Fatalf("attempt after the refused start = %+v, %v; want it untouched", row, err)
	}
	if _, err := svc.Start(f.ctx, f.session, testCallback, prep.AttemptID, "app-1", "s3cr3t"); err != nil {
		t.Fatalf("start at the prepared address: %v", err)
	}
}

// A provider without registration reuses the supplied client only at
// the callback it was entered for; another address asks again.
func TestServerTargetReusesSuppliedClientForSameBinding(t *testing.T) {
	f := newFixture(t, oauthtest.WithoutRegistration(), oauthtest.WithStaticClient("app-1", "s3cr3t"))
	id := f.seedServer("helper")
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "", id, "/plugins/catalog")
	if err != nil || !prep.NeedsClient {
		t.Fatalf("prepare = %+v, %v; want the advanced dialog", prep, err)
	}
	started, err := svc.Start(f.ctx, f.session, testCallback, prep.AttemptID, "app-1", "s3cr3t")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatal(err)
	}
	code := f.consent(started.AuthorizeURL).Query().Get("code")
	cred, err := svc.Exchange(f.ctx, cb, code, f.as.URL)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	f.install(cred, mcp.AuthModeManual, "")

	again, err := svc.Prepare(f.ctx, f.session, testCallback, "", id, "/plugins/catalog")
	if err != nil || again.NeedsClient || again.CallbackURL != testCallback.CallbackURL() {
		t.Fatalf("second prepare = %+v, %v; want the supplied client reused", again, err)
	}
	other := mustBrowserCallback("http://localhost:8080", "localhost:8080")
	elsewhere, err := svc.Prepare(f.ctx, f.session, other, "", id, "/plugins/catalog")
	if err != nil {
		t.Fatalf("prepare at another address: %v", err)
	}
	if !elsewhere.NeedsClient || elsewhere.CallbackURL != other.CallbackURL() {
		t.Fatalf("prepare at another address = %+v; want its own dialog and callback", elsewhere)
	}
}

// An unadvertised issuer parameter is optional, but a present value is
// always compared with the recorded issuer.
func TestIssuerParameterCombinations(t *testing.T) {
	f := newFixture(t, oauthtest.WithMetadataVariant(func(doc map[string]any) {
		doc["authorization_response_iss_parameter_supported"] = false
	}))
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatal(err)
	}
	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatal(err)
	}
	code := f.consent(prep.AuthorizeURL).Query().Get("code")
	if _, err := svc.Exchange(f.ctx, cb, code, "https://attacker.example"); !errors.Is(err, ErrIssuerMismatch) {
		t.Fatalf("foreign issuer with unadvertised support = %v, want ErrIssuerMismatch", err)
	}
	if _, err := svc.Exchange(f.ctx, cb, code, ""); err != nil {
		t.Fatalf("missing issuer with unadvertised support = %v, want success", err)
	}

	again, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatal(err)
	}
	cb, err = svc.Resolve(f.ctx, again.State)
	if err != nil {
		t.Fatal(err)
	}
	code = f.consent(again.AuthorizeURL).Query().Get("code")
	if _, err := svc.Exchange(f.ctx, cb, code, f.as.URL); err != nil {
		t.Fatalf("matching issuer with unadvertised support = %v, want success", err)
	}
}

// A ready attempt is claimed exactly once under concurrent callers.
func TestConcurrentClaimsHaveOneWinner(t *testing.T) {
	f := newFixture(t)
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatal(err)
	}
	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Go(func() { results <- svc.Claim(f.ctx, cb) })
	}
	wg.Wait()
	close(results)
	wins, losses := 0, 0
	for err := range results {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ErrAttemptState):
			losses++
		default:
			t.Fatalf("claim = %v; want nil or ErrAttemptState", err)
		}
	}
	if wins != 1 || losses != 1 {
		t.Fatalf("concurrent claims: %d winners, %d losers; want one each", wins, losses)
	}
}

// A logout that commits after the exchange is still caught by the
// transactional fence, so it cannot activate credentials.
func TestSessionFenceStopsActivationAfterTheExchange(t *testing.T) {
	f := newFixture(t)
	id := f.seedServer("helper")
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "", id, "/plugins/catalog")
	if err != nil {
		t.Fatal(err)
	}
	cb, err := svc.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Claim(f.ctx, cb); err != nil {
		t.Fatal(err)
	}
	code := f.consent(prep.AuthorizeURL).Query().Get("code")
	if _, err := svc.Exchange(f.ctx, cb, code, f.as.URL); err != nil {
		t.Fatalf("exchange before logout: %v", err)
	}
	if err := f.sessions.Revoke(f.ctx, f.session); err != nil {
		t.Fatal(err)
	}
	if err := svc.Fence(f.ctx, f.queries, cb); !errors.Is(err, ErrSessionLost) {
		t.Fatalf("commit fence after logout = %v, want ErrSessionLost", err)
	}
}

// An unexpired attempt and its session survive a store reopen: a
// restart between consent and return can still finish the sign-in.
func TestAttemptSurvivesAStoreReopen(t *testing.T) {
	f := newFixture(t)
	svc := f.service(nil)
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatal(err)
	}

	if err := f.sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	f.sqlDB = testdb.Open(t, false)
	f.queries = db.New(f.sqlDB)
	master, err := vault.NewMasterAEAD(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f.store, err = vault.NewStore(f.sqlDB, master)
	if err != nil {
		t.Fatal(err)
	}
	f.sessions = auth.NewVaultSessions(f.store)

	restarted := f.service(nil)
	cb, err := restarted.Resolve(f.ctx, prep.State)
	if err != nil {
		t.Fatalf("attempt after reopen: %v", err)
	}
	if err := restarted.VerifySession(f.ctx, cb); err != nil {
		t.Fatalf("session after reopen: %v", err)
	}
	if err := restarted.Claim(f.ctx, cb); err != nil {
		t.Fatalf("claim after reopen: %v", err)
	}
}

// A broken first authorization server does not hide a valid later one.
func TestPrepareSkipsAnUnreachableAuthorizationServer(t *testing.T) {
	f := newFixture(t)
	var resource *httptest.Server
	resource = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-protected-resource" {
			_, _ = w.Write([]byte(`{"resource":"` + resource.URL + `","authorization_servers":["https://127.0.0.1:1/dead","` + f.as.URL + `"]}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer resource.Close()
	svc := f.service(func(cfg *Config) { cfg.Catalog = fakeCatalog{url: resource.URL, title: "Fixture Remote"} })
	prep, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if err != nil {
		t.Fatalf("prepare past a dead first issuer: %v", err)
	}
	if !strings.HasPrefix(prep.AuthorizeURL, f.as.URL) {
		t.Fatalf("authorization URL = %q; want the reachable issuer", prep.AuthorizeURL)
	}
}

// A configured client-ID metadata document that is reachable but
// rejected must not silently fall back to dynamic registration.
func TestConfiguredClientMetadataDocumentIsNotBypassed(t *testing.T) {
	doc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"client_id":"https://elsewhere.example/client.json","client_name":"x","redirect_uris":[]}`))
	}))
	defer doc.Close()
	document := doc.URL + "/client.json"
	f := newFixture(t, oauthtest.WithClientIDMetadataDocument(document, testOrigin+"/api/mcp/oauth/callback"))
	svc := f.service(func(cfg *Config) {
		cfg.MetadataURLs = map[string]string{f.as.URL: document}
		cfg.Client = func(destination string, _ bool) (*http.Client, error) {
			if destination == document {
				return doc.Client(), nil
			}
			return f.as.Client(), nil
		}
	})
	_, err := svc.Prepare(f.ctx, f.session, testCallback, "io.github.x/remote", "", "/plugins/catalog")
	if !errors.Is(err, ErrProvider) {
		t.Fatalf("prepare with a rejected configured document = %v, want ErrProvider", err)
	}
	for _, r := range f.as.Requests() {
		if r.Path == "/register" {
			t.Fatal("a rejected configured document fell through to dynamic registration")
		}
	}
}

// The zero-value seam takes the production policy: a loopback provider
// is refused unless the credential carries the approval. The approved
// request dials and fails only on certificate trust.
func TestDefaultProtocolClientFollowsTheApproval(t *testing.T) {
	as := oauthtest.Start(t)
	svc := NewService(nil, nil, nil, Config{})

	denied, err := svc.cfg.Client(as.URL, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := denied.Get(as.URL); !errors.Is(err, security.ErrPrivateDenied) {
		t.Fatalf("unapproved loopback request = %v, want ErrPrivateDenied", err)
	}

	approved, err := svc.cfg.Client(as.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	var certErr *tls.CertificateVerificationError
	if _, err := approved.Get(as.URL); !errors.As(err, &certErr) {
		t.Fatalf("approved loopback request = %v, want only a certificate-trust failure", err)
	}
}
