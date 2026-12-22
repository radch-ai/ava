package mcpservers

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/auth"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/api/catalog"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/mcpauth"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/oauthtest"
	"github.com/radch-ai/ava/backend/internal/security"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// The sign-in surface end to end, mounted exactly as the binary mounts
// it — the handlers behind the session middleware, with the callback as
// the one public route — over the real store, vault and session store,
// against a real TLS authorization server and a Bearer-protected MCP
// fixture. Consent is the fixture's real consent screen; the callback
// is the real redirect target with the browser-binding cookie and
// without the session cookie, exactly as a cross-site return arrives.

const oauthOrigin = "http://127.0.0.1:8080"

// oauthHost is the request authority that origin names.
const oauthHost = "127.0.0.1:8080"

// oauthClock is the injected clock of the grant store and the service.
type oauthClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *oauthClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the fake clock forward.
func (c *oauthClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// oauthCatalog answers one catalog entry whose install template points
// at the protected MCP fixture.
type oauthCatalog struct{ url string }

func (c oauthCatalog) Metadata(_ context.Context, name string) (apitypes.CatalogServerDetail, error) {
	return apitypes.CatalogServerDetail{Name: name, Title: "Fixture Remote"}, nil
}

func (c oauthCatalog) Install(_ context.Context, name string) (apitypes.CatalogInstallTemplate, error) {
	return apitypes.CatalogInstallTemplate{
		Name: name, InstallName: "Fixture Remote", Transports: []string{"http"},
		Remote: &apitypes.CatalogRemoteInstall{URL: c.url},
	}, nil
}

// titledCatalog answers the same entry as inner, with another title
// (empty = none), so a test can pin how a catalog name reaches a row.
type titledCatalog struct {
	inner mcpauth.CatalogResolver
	title string
}

func (c titledCatalog) Metadata(ctx context.Context, name string) (apitypes.CatalogServerDetail, error) {
	detail, err := c.inner.Metadata(ctx, name)
	detail.Title = c.title
	return detail, err
}

func (c titledCatalog) Install(ctx context.Context, name string) (apitypes.CatalogInstallTemplate, error) {
	tpl, err := c.inner.Install(ctx, name)
	tpl.InstallName = c.title
	return tpl, err
}

// failingCatalog answers a draft's catalog lookup with err, so a test
// can pin how prepare reports an unusable entry.
type failingCatalog struct {
	inner mcpauth.CatalogResolver
	err   error
}

func (c failingCatalog) Metadata(ctx context.Context, name string) (apitypes.CatalogServerDetail, error) {
	if c.err != nil {
		return apitypes.CatalogServerDetail{}, c.err
	}
	return c.inner.Metadata(ctx, name)
}

func (c failingCatalog) Install(ctx context.Context, name string) (apitypes.CatalogInstallTemplate, error) {
	return c.inner.Install(ctx, name)
}

type oauthStack struct {
	t        *testing.T
	ctx      context.Context
	sqlDB    *sql.DB
	queries  *db.Queries
	vault    *vault.Store
	sessions auth.Sessions
	manager  *mcp.Manager
	grants   *mcpauth.GrantStore
	as       *oauthtest.Server
	mcp      *mcptest.Server
	clock    *oauthClock
	deps     OAuthDeps
	handler  http.Handler
	session  string
	host     string
}

// oauthMCPValidator, when a test sets it before building the stack,
// replaces the MCP fixture's access-token check.
var oauthMCPValidator func(string) bool

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// oauthStackGrantClient lets one test observe the approval the stack's
// grant store forwards on a refresh; nil keeps the fixture client.
var oauthStackGrantClient func(destination string, allowPrivateNetwork bool) (*http.Client, error)

// newOAuthStack builds the surface; configure adjusts the sign-in
// service for one test.
func newOAuthStack(t *testing.T, configure func(*mcpauth.Config), asOpts ...oauthtest.Option) *oauthStack {
	t.Helper()
	ctx := context.Background()
	sqlDB := testdb.Open(t, false)
	queries := db.New(sqlDB)
	vaultStore := newTestStore(t, sqlDB)
	sessions := auth.NewVaultSessions(vaultStore)
	as := oauthtest.Start(t, asOpts...)
	validator := as.IsValidAccessToken
	if oauthMCPValidator != nil {
		validator = oauthMCPValidator
	}
	mcpFixture := mcptest.Start(t, mcptest.WithOAuth(as.URL, validator))
	clock := &oauthClock{t: time.Now()}
	client := func(destination string, allowPrivateNetwork bool) (*http.Client, error) {
		if oauthStackGrantClient != nil {
			return oauthStackGrantClient(destination, allowPrivateNetwork)
		}
		return as.Client(), nil
	}
	grants := mcpauth.NewGrantStore(sqlDB, vaultStore, mcpauth.GrantOptions{Client: client, Now: clock.Now})
	cfg := mcpauth.Config{
		Sessions: sessions, Catalog: oauthCatalog{url: mcpFixture.URL}, Grants: grants,
		Client:           client,
		NewInstallPolicy: func(string) (bool, bool) { return true, true },
		Now:              clock.Now,
	}
	if configure != nil {
		configure(&cfg)
	}
	service := mcpauth.NewService(sqlDB, queries, vaultStore, cfg)
	manager := mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	deps := OAuthDeps{Service: service, Grants: grants, Manager: manager, SQLDB: sqlDB, Queries: queries, Vault: vaultStore}
	throttle := api.NewThrottle(time.Nanosecond)
	mux := http.NewServeMux()
	mux.Handle("POST /mcp/oauth/prepare", api.Log(zerolog.Nop(), deps.Prepare))
	mux.Handle("POST /mcp/oauth/attempts/{id}/start", api.Log(zerolog.Nop(), deps.Start))
	mux.Handle("GET /mcp/oauth/callback", api.Log(zerolog.Nop(), deps.Callback))
	mux.Handle("PATCH /mcp/servers/{id}",
		api.Log(zerolog.Nop(), Update(throttle, manager, newTestSupervisor(t), sqlDB, queries, vaultStore, nil, zerolog.Nop(), grants)))
	mux.Handle("DELETE /mcp/servers/{id}",
		api.Log(zerolog.Nop(), Delete(throttle, manager, newTestSupervisor(t), queries, vaultStore, nil, grants)))
	middleware, err := auth.NewMiddleware("ui-token", sessions)
	if err != nil {
		t.Fatal(err)
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	s := &oauthStack{
		t: t, ctx: ctx, sqlDB: sqlDB, queries: queries, vault: vaultStore, sessions: sessions,
		manager: manager, grants: grants, as: as, mcp: mcpFixture, clock: clock, deps: deps,
		handler: middleware.Authenticate(mux, "GET /mcp/oauth/callback"),
		session: base64.RawURLEncoding.EncodeToString(raw[:]),
		host:    oauthHost,
	}
	if err := sessions.Create(ctx, s.session, nil); err != nil {
		t.Fatal(err)
	}
	return s
}

// request runs one request through the chain with exactly the cookies
// given: the session cookie for the API, the binding cookie alone for
// the cross-site return.
func (s *oauthStack) request(method, target, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	return s.requestHost(method, s.host, target, oauthOrigin, body, cookies...)
}

// requestOrigin runs one request with an explicit Origin: "" omits
// the header, "null" sends the string a hostile browser would.
func (s *oauthStack) requestOrigin(method, target, origin, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	return s.requestHost(method, s.host, target, origin, body, cookies...)
}

// requestHost runs one request with the request authority a real
// browser would dial, independent of whichever Origin the test sends.
func (s *oauthStack) requestHost(method, host, target, origin, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	s.t.Helper()
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, s.buildRequest(method, host, target, origin, body, cookies...))
	return rec
}

// buildRequest is one request through the middleware chain: the
// authority, the optional Origin and exactly the cookies given.
func (s *oauthStack) buildRequest(method, host, target, origin, body string, cookies ...*http.Cookie) *http.Request {
	s.t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = host
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	return req
}

// callbackErr is callbackTo for a return whose handler error the test
// reads: the production router hands that error to api.Log.
func (s *oauthStack) callbackErr(host, target string, cookies ...*http.Cookie) (*httptest.ResponseRecorder, error) {
	s.t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		s.t.Fatal(err)
	}
	u.Path = strings.TrimPrefix(u.Path, "/api")
	rec := httptest.NewRecorder()
	err = s.deps.Callback(rec, s.buildRequest(http.MethodGet, host, u.RequestURI(), "", "", cookies...))
	return rec, err
}

func (s *oauthStack) sessionCookie() *http.Cookie {
	return &http.Cookie{Name: "ava_session", Value: s.session}
}

// attemptCount counts the pending attempts a refused request could
// have left behind.
func (s *oauthStack) attemptCount() int {
	s.t.Helper()
	var n int
	if err := s.sqlDB.QueryRow(`SELECT COUNT(*) FROM mcp_oauth_attempts`).Scan(&n); err != nil {
		s.t.Fatal(err)
	}
	return n
}

type prepared struct {
	apitypes.PrepareOAuthResponse
	binding *http.Cookie
}

const catalogTarget = `{"catalogName":"io.github.x/remote","returnTo":"/plugins/catalog"}`

// serverTarget is a prepare body for an installed server.
func serverTarget(id string) string {
	return `{"serverId":"` + id + `","returnTo":"/plugins/installed/mcp/` + id + `"}`
}

// prepare opens a sign-in from the default browser context and
// returns the answer with the attempt's binding cookie.
func (s *oauthStack) prepare(body string) prepared {
	return s.prepareAt(s.host, oauthOrigin, body)
}

// prepareAt opens a sign-in from an explicit browser context.
func (s *oauthStack) prepareAt(host, origin, body string) prepared {
	s.t.Helper()
	return s.answer(s.requestHost(http.MethodPost, host, "/mcp/oauth/prepare", origin, body, s.sessionCookie()))
}

// answer reads a prepare response together with its attempt's binding
// cookie.
func (s *oauthStack) answer(rec *httptest.ResponseRecorder) prepared {
	s.t.Helper()
	if rec.Code != http.StatusOK {
		s.t.Fatalf("prepare = %d: %s", rec.Code, rec.Body.String())
	}
	var resp apitypes.PrepareOAuthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		s.t.Fatal(err)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == mcpauth.CallbackCookieName(resp.AttemptID) {
			return prepared{PrepareOAuthResponse: resp, binding: c}
		}
	}
	s.t.Fatalf("prepare set no binding cookie for attempt %q", resp.AttemptID)
	return prepared{}
}

// callback is one request to a provider return location, arriving at
// the location's own authority and without an Origin header, as a
// cross-site browser navigation does.
func (s *oauthStack) callback(target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	s.t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		s.t.Fatal(err)
	}
	host := u.Host
	if host == "" {
		host = s.host
	}
	return s.callbackTo(host, target, cookies...)
}

// callbackTo sends the provider return to an explicit request
// authority, for a return that does not arrive where it was registered.
func (s *oauthStack) callbackTo(host, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	s.t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		s.t.Fatal(err)
	}
	// The binary strips /api before the backend mux sees the return.
	u.Path = strings.TrimPrefix(u.Path, "/api")
	return s.requestHost(http.MethodGet, host, u.RequestURI(), "", "", cookies...)
}

// consented is the callback the provider's consent screen sends the
// browser to, with the binding cookie and without the session cookie.
func (s *oauthStack) consented(p prepared, deny bool) *httptest.ResponseRecorder {
	s.t.Helper()
	target := s.as.Consent(s.t, p.AuthorizeURL)
	if deny {
		target = s.as.Deny(s.t, p.AuthorizeURL)
	}
	return s.callback(target, p.binding)
}

// redirect reads a same-origin redirect to a plugin page.
func (s *oauthStack) redirect(rec *httptest.ResponseRecorder) *url.URL {
	s.t.Helper()
	if rec.Code != http.StatusSeeOther {
		s.t.Fatalf("callback = %d %q; want a redirect", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Host != "" || !strings.HasPrefix(loc.Path, "/plugins") {
		s.t.Fatalf("callback Location = %q; want a same-origin plugin path", rec.Header().Get("Location"))
	}
	return loc
}

// connect completes a sign-in through the fixture's consent screen and
// returns the installed server id; the attempt and its cookie are
// finished afterwards.
func (s *oauthStack) connect(p prepared) string {
	s.t.Helper()
	rec := s.consented(p, false)
	loc := s.redirect(rec)
	if loc.Query().Get("oauth") != "connected" {
		s.t.Fatalf("a completed sign-in returned to %q", loc)
	}
	if _, err := s.queries.GetMcpOAuthAttempt(s.ctx, p.AttemptID); err == nil {
		s.t.Fatal("a completed attempt survived")
	}
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == p.binding.Name && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		s.t.Fatal("the completed attempt's cookie was not cleared")
	}
	return strings.TrimPrefix(loc.Path, "/plugins/installed/mcp/")
}

// seedServer inserts one installed HTTP server pointing at the protected
// fixture and returns its id.
func (s *oauthStack) seedServer(name, url string, opts ...func(*db.CreateMcpServerParams)) string {
	s.t.Helper()
	return testdb.SeedMcpServer(s.t, s.sqlDB, name, url, opts...)
}

func (s *oauthStack) row(id string) db.McpServer {
	s.t.Helper()
	row, err := s.queries.GetMcpServer(s.ctx, id)
	if err != nil {
		s.t.Fatalf("read server %q: %v", id, err)
	}
	return row
}

// serverCount is the number of installed servers.
func (s *oauthStack) serverCount() int {
	s.t.Helper()
	rows, err := s.queries.ListMcpServers(s.ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	return len(rows)
}

// A catalog sign-in installs one server whose live connection carries
// the exchanged grant — and nothing is installed before consent.
func TestOAuthConnectInstallsCatalogServer(t *testing.T) {
	s := newOAuthStack(t, nil)
	p := s.prepare(catalogTarget)
	if p.Setup != nil || p.AuthorizeURL == "" {
		t.Fatalf("preparation = %+v; want an authorization URL for a new install", p.PrepareOAuthResponse)
	}
	if c := p.binding; !c.HttpOnly || c.SameSite != http.SameSiteLaxMode ||
		c.Path != "/api/mcp/oauth/callback" || c.MaxAge != 600 || c.Secure || c.Value == "" {
		t.Fatalf("binding cookie = %+v; want HttpOnly Lax, callback-scoped, attempt-lived", c)
	}
	if s.serverCount() != 0 {
		t.Fatal("a server was installed before consent")
	}

	id := s.connect(p)
	row := s.row(id)
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("installed id = %q, want a UUID: %v", id, err)
	}
	if row.Name != "Fixture Remote" || row.ToolPrefix != "Fixture_Remote" ||
		row.AuthMode != mcp.AuthModeOAuth || row.OauthGeneration == "" ||
		row.Url.String != s.mcp.URL || row.Enabled == 0 || !row.CatalogName.Valid {
		t.Fatalf("installed row = %+v", row)
	}
	cred, err := s.grants.Load(s.ctx, id)
	if err != nil || cred.Generation != row.OauthGeneration || !s.as.IsValidAccessToken(cred.AccessToken) || cred.RefreshToken == "" {
		t.Fatalf("installed grant err=%v", err)
	}
	if countTools(t, s.sqlDB) == 0 {
		t.Fatal("the verified listing was not published")
	}
	if _, live := s.manager.Get(id); !live {
		t.Fatal("the verified connection is not live")
	}
	if got := s.mcp.Header("Authorization"); got != "Bearer "+cred.AccessToken {
		t.Fatalf("the server saw %q; want the exchanged Bearer token", got)
	}
}

// Signing in again for an installed server replaces its credentials on
// the same row: a new generation, the operator's state untouched.
func TestOAuthReauthorizationReplacesCredentialsOnSameServer(t *testing.T) {
	s := newOAuthStack(t, nil)
	id := s.connect(s.prepare(catalogTarget))
	first := s.row(id)
	if rec := s.request(http.MethodPatch, "/mcp/servers/"+id, `{"name":"Renamed Helper"}`, s.sessionCookie()); rec.Code != http.StatusOK {
		t.Fatalf("rename = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.queries.ToggleToolEnabled(s.ctx, db.ToggleToolEnabledParams{Enabled: 0, ID: id + ":echo"}); err != nil {
		t.Fatal(err)
	}

	p := s.prepare(serverTarget(id))
	if again := s.connect(p); again != id {
		t.Fatalf("reauthorization installed %q beside %q", again, id)
	}
	second := s.row(id)
	if s.serverCount() != 1 || second.AuthMode != mcp.AuthModeOAuth || second.OauthGeneration == first.OauthGeneration ||
		second.Name != "Renamed Helper" || second.Enabled == 0 {
		t.Fatalf("row after reauthorization = %+v", second)
	}
	tools, err := s.queries.ListMcpServerTools(s.ctx, sql.NullString{String: id, Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools {
		if tool.Name == "echo" && tool.Enabled != 0 {
			t.Fatal("signing in again re-enabled a tool the operator disabled")
		}
	}
	// The live connection serves the replacement grant.
	source, _, err := s.grants.Resolve(s.ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := source.Token(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := s.grants.Load(s.ctx, id)
	if err != nil || tok != cred.AccessToken || cred.Generation != second.OauthGeneration {
		t.Fatalf("live source does not serve the replacement grant: %v", err)
	}
}

// A disabled server receives its new credentials and nothing else: no
// listing, no live client, and it stays disabled.
func TestOAuthDisabledServerKeepsItsState(t *testing.T) {
	s := newOAuthStack(t, nil)
	id := s.connect(s.prepare(catalogTarget))
	if rec := s.request(http.MethodPatch, "/mcp/servers/"+id, `{"enabled":false}`, s.sessionCookie()); rec.Code != http.StatusOK {
		t.Fatalf("disable = %d %s", rec.Code, rec.Body.String())
	}
	before := s.row(id).OauthGeneration

	if again := s.connect(s.prepare(serverTarget(id))); again != id {
		t.Fatalf("reauthorization installed %q", again)
	}
	after := s.row(id)
	if after.Enabled != 0 || after.AuthMode != mcp.AuthModeOAuth || after.OauthGeneration == before {
		t.Fatalf("disabled row after reauthorization = %+v", after)
	}
	if _, live := s.manager.Get(id); live {
		t.Fatal("a disabled server got a live client")
	}
	cred, err := s.grants.Load(s.ctx, id)
	if err != nil || cred.Generation != after.OauthGeneration {
		t.Fatalf("disabled server's grant err=%v", err)
	}
}

// Every way a sign-in can fail leaves no server, no grant and no
// reusable attempt behind.
func TestOAuthFailuresLeaveNothingBehind(t *testing.T) {
	const withSource = `{"catalogName":"io.github.x/remote","returnTo":"/plugins/catalog?source=featured"}`
	t.Run("denied consent returns with a reason", func(t *testing.T) {
		s := newOAuthStack(t, nil)
		loc := s.redirect(s.consented(s.prepare(withSource), true))
		if loc.Path != "/plugins/catalog" || loc.Query().Get("oauth_error") != mcpauth.ReasonDenied ||
			loc.Query().Get("oauth_name") != "Fixture Remote" || loc.Query().Get("source") != "featured" {
			t.Fatalf("denied return = %s", loc)
		}
		if s.serverCount() != 0 {
			t.Fatal("a denied sign-in installed a server")
		}
	})
	t.Run("a server target's denial carries no catalog name", func(t *testing.T) {
		s := newOAuthStack(t, nil)
		helperID := s.seedServer("Helper", s.mcp.URL)
		loc := s.redirect(s.consented(s.prepare(serverTarget(helperID)), true))
		if loc.Path != "/plugins/installed/mcp/"+helperID || loc.Query().Get("oauth_error") != mcpauth.ReasonDenied ||
			loc.Query().Get("oauth_name") != "" {
			t.Fatalf("server-target denial = %s", loc)
		}
		if s.serverCount() != 1 {
			t.Fatalf("servers after a denied sign-in = %d, want the seeded row alone", s.serverCount())
		}
	})
	t.Run("unknown state gets a static failure page", func(t *testing.T) {
		s := newOAuthStack(t, nil)
		rec := s.callback(oauthOrigin + "/api/mcp/oauth/callback?state=bogus&code=x")
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" ||
			!strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") || strings.Contains(rec.Body.String(), "bogus") {
			t.Fatalf("unknown-state callback = %d %q %q", rec.Code, rec.Header(), rec.Body.String())
		}
	})
	t.Run("forged binding is refused and its cookie cleared", func(t *testing.T) {
		s := newOAuthStack(t, nil)
		p := s.prepare(catalogTarget)
		rec := s.callback(s.as.Consent(t, p.AuthorizeURL), &http.Cookie{Name: p.binding.Name, Value: "forged"})
		if rec.Code != http.StatusBadRequest || s.serverCount() != 0 {
			t.Fatalf("forged binding = %d, servers=%d", rec.Code, s.serverCount())
		}
		cleared := false
		for _, c := range rec.Result().Cookies() {
			if c.Name == p.binding.Name && c.MaxAge < 0 {
				cleared = true
			}
		}
		if !cleared {
			t.Fatal("the forged attempt's cookie was not cleared")
		}
	})
	t.Run("a completed attempt cannot be replayed", func(t *testing.T) {
		s := newOAuthStack(t, nil)
		p := s.prepare(catalogTarget)
		target := s.as.Consent(t, p.AuthorizeURL)
		s.redirect(s.callback(target, p.binding))
		if rec := s.callback(target, p.binding); rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
			t.Fatalf("replay = %d %q; want the failure page", rec.Code, rec.Header().Get("Location"))
		}
		if s.serverCount() != 1 {
			t.Fatal("a replay changed the installed servers")
		}
	})
	t.Run("logout during sign-in prevents activation", func(t *testing.T) {
		s := newOAuthStack(t, nil)
		p := s.prepare(catalogTarget)
		if err := s.sessions.Revoke(s.ctx, s.session); err != nil {
			t.Fatal(err)
		}
		loc := s.redirect(s.consented(p, false))
		if loc.Query().Get("oauth_error") != mcpauth.ReasonSessionLost || s.serverCount() != 0 {
			t.Fatalf("logged-out return = %s, servers=%d", loc, s.serverCount())
		}
	})
	t.Run("a foreign issuer is refused before the code is exchanged", func(t *testing.T) {
		s := newOAuthStack(t, nil)
		p := s.prepare(catalogTarget)
		u, err := url.Parse(s.as.Consent(t, p.AuthorizeURL))
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("iss", "https://attacker.example")
		u.RawQuery = q.Encode()
		loc := s.redirect(s.callback(u.String(), p.binding))
		if loc.Query().Get("oauth_error") != mcpauth.ReasonIssuerMismatch || s.serverCount() != 0 {
			t.Fatalf("foreign-issuer return = %s, servers=%d", loc, s.serverCount())
		}
		for _, r := range s.as.Requests() {
			if r.GrantType == "authorization_code" {
				t.Fatal("a code from a foreign issuer was exchanged")
			}
		}
	})
	t.Run("a store fault is a 500, not an unknown return", func(t *testing.T) {
		s := newOAuthStack(t, nil)
		p := s.prepare(catalogTarget)
		target := s.as.Consent(t, p.AuthorizeURL)
		mustExec(t, s.sqlDB, `DROP TABLE mcp_oauth_attempts`)
		rec := s.callback(target, p.binding)
		if rec.Code != http.StatusInternalServerError || rec.Header().Get("Location") != "" ||
			!strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
			t.Fatalf("store-fault callback = %d %q", rec.Code, rec.Header())
		}
	})
	t.Run("a failed cleanup is returned for the log", func(t *testing.T) {
		s := newOAuthStack(t, nil)
		p := s.prepare(catalogTarget)
		mustExec(t, s.sqlDB, `CREATE TRIGGER fail_discard BEFORE DELETE ON mcp_oauth_attempts
			BEGIN SELECT RAISE(ABORT, 'discard down'); END;`)
		rec, err := s.callbackErr(s.host, s.as.Deny(t, p.AuthorizeURL), p.binding)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("denied return = %d %s, want the redirect kept", rec.Code, rec.Body.String())
		}
		if err == nil || !strings.Contains(err.Error(), "discard down") {
			t.Fatalf("handler error = %v, want the failed cleanup for the log", err)
		}
	})
}

// prepare refuses what it cannot trust before any provider or server
// is contacted.
func TestOAuthPrepareRefusals(t *testing.T) {
	s := newOAuthStack(t, nil)
	if rec := s.request(http.MethodPost, "/mcp/oauth/prepare", catalogTarget); rec.Code != http.StatusUnauthorized {
		t.Fatalf("prepare without a session = %d, want 401", rec.Code)
	}
	if rec := s.request(http.MethodPost, "/mcp/oauth/attempts/abcdefghijklmnop/start", `{"clientId":"x"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("start without a session = %d, want 401", rec.Code)
	}
	alias := httptest.NewRequest(http.MethodPost, "/mcp/oauth/prepare", strings.NewReader(catalogTarget))
	alias.Host = oauthHost
	alias.Header.Set("Origin", "https://alias.example")
	alias.AddCookie(s.sessionCookie())
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, alias)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("prepare from an alias origin = %d, want 403", rec.Code)
	}
	for name, bad := range map[string]string{
		"two targets":       `{"catalogName":"a","serverId":"b","returnTo":"/plugins/catalog"}`,
		"no target":         `{"returnTo":"/plugins/catalog"}`,
		"foreign return":    `{"catalogName":"io.github.x/remote","returnTo":"https://evil.example/"}`,
		"unknown return":    `{"catalogName":"io.github.x/remote","returnTo":"/admin"}`,
		"missing return":    `{"catalogName":"io.github.x/remote"}`,
		"unknown server":    `{"serverId":"missing","returnTo":"/plugins/catalog"}`,
		"missing return to": `{"serverId":"x"}`,
	} {
		if rec := s.request(http.MethodPost, "/mcp/oauth/prepare", bad, s.sessionCookie()); rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
			t.Fatalf("%s: %d %s; want 400 or 404", name, rec.Code, rec.Body.String())
		}
	}
	if len(s.as.Requests()) != 0 || s.mcp.Calls() != 0 {
		t.Fatalf("a refused sign-in contacted the provider (%d) or the server (%d)", len(s.as.Requests()), s.mcp.Calls())
	}
	// The target count is one rule with one message, request included.
	for _, body := range []string{
		`{"catalogName":"a","serverId":"b","returnTo":"/plugins/catalog"}`,
		`{"catalogName":"a","request":{"name":"x","transport":"http","url":"https://x.example/mcp"},"returnTo":"/plugins/catalog"}`,
		`{"returnTo":"/plugins/catalog"}`,
	} {
		rec := s.request(http.MethodPost, "/mcp/oauth/prepare", body, s.sessionCookie())
		if rec.Code != http.StatusBadRequest ||
			!strings.Contains(rec.Body.String(), "Provide exactly one of catalogName, serverId or request") {
			t.Fatalf("prepare %s = %d %s; want the one-target refusal", body, rec.Code, rec.Body.String())
		}
	}
	// A catalog prepare answers no display name: the caller prefills the
	// dialog from the install template instead.
	ok := s.request(http.MethodPost, "/mcp/oauth/prepare", catalogTarget, s.sessionCookie())
	if ok.Code != http.StatusOK {
		t.Fatalf("catalog prepare = %d %s", ok.Code, ok.Body.String())
	}
	if strings.Contains(ok.Body.String(), `"name"`) {
		t.Fatalf("prepare body carries a name: %s", ok.Body.String())
	}
	testdb.SeedMcpServer(t, s.sqlDB, "Fixture.Remote", "https://taken.example/mcp")
	attempts, providerRequests, serverCalls := s.attemptCount(), len(s.as.Requests()), s.mcp.Calls()
	rec = s.request(http.MethodPost, "/mcp/oauth/prepare", catalogTarget, s.sessionCookie())
	if rec.Code != http.StatusConflict {
		t.Fatalf("prepare over a taken prefix = %d, want 409", rec.Code)
	}
	if want := `{"message":"Another server already uses the tool prefix \"Fixture_Remote\". Change the name."}`; strings.TrimSpace(rec.Body.String()) != want {
		t.Errorf("body = %s, want %s", rec.Body.String(), want)
	}
	if s.attemptCount() != attempts || len(s.as.Requests()) != providerRequests || s.mcp.Calls() != serverCalls {
		t.Fatalf("taken-prefix refusal had side effects: attempts %d→%d provider %d→%d server %d→%d",
			attempts, s.attemptCount(), providerRequests, len(s.as.Requests()), serverCalls, s.mcp.Calls())
	}
}

// A card's catalog target is trimmed before the one-target rule and
// bounded like create and the dialog draft, before any catalog work.
func TestOAuthPrepareCardCatalogNameValidation(t *testing.T) {
	s := newOAuthStack(t, nil)
	if rec := s.request(http.MethodPost, "/mcp/oauth/prepare",
		`{"catalogName":"  ","returnTo":"/plugins/catalog"}`, s.sessionCookie()); rec.Code != http.StatusBadRequest ||
		body(rec) != `{"message":"Provide exactly one of catalogName, serverId or request"}` {
		t.Fatalf("whitespace catalogName = %d %s; want the one-target refusal", rec.Code, body(rec))
	}
	if rec := s.request(http.MethodPost, "/mcp/oauth/prepare",
		`{"catalogName":"`+strings.Repeat("x", catalog.MaxParamLen+1)+`","returnTo":"/plugins/catalog"}`,
		s.sessionCookie()); rec.Code != http.StatusBadRequest || body(rec) != `{"message":"Catalog name too long"}` {
		t.Fatalf("overlong catalogName = %d %s; want the catalog bound", rec.Code, body(rec))
	}
	// A second target makes the request a target-count refusal; the
	// one-target rule answers before the catalog bound.
	for _, tc := range []struct{ name, extra string }{
		{"serverId", `"serverId":"helper"`},
		{"request", `"request":{}`},
	} {
		if rec := s.request(http.MethodPost, "/mcp/oauth/prepare",
			`{"catalogName":"`+strings.Repeat("x", catalog.MaxParamLen+1)+`",`+tc.extra+`}`,
			s.sessionCookie()); rec.Code != http.StatusBadRequest ||
			body(rec) != `{"message":"Provide exactly one of catalogName, serverId or request"}` {
			t.Fatalf("overlong catalogName with %s = %d %s; want the one-target refusal", tc.name, rec.Code, body(rec))
		}
	}
	if s.attemptCount() != 0 || len(s.as.Requests()) != 0 || s.mcp.Calls() != 0 {
		t.Fatalf("refused card prepare had side effects: attempts %d provider %d server %d",
			s.attemptCount(), len(s.as.Requests()), s.mcp.Calls())
	}
}

// draftPrepareBody renders one dialog draft as prepare's body.
func draftPrepareBody(t *testing.T, req apitypes.CreateMcpServerRequest) string {
	t.Helper()
	body, err := json.Marshal(apitypes.PrepareOAuthRequest{
		Request: &req, ReturnTo: "/plugins/catalog",
	})
	if err != nil {
		t.Fatalf("encode draft: %v", err)
	}
	return string(body)
}

// A stdio draft has no sign-in path: the transport rule answers before
// any provider work.
func TestOAuthPrepareDraftRefusesANonHttpTransport(t *testing.T) {
	s := newOAuthStack(t, nil)
	rec := s.request(http.MethodPost, "/mcp/oauth/prepare", draftPrepareBody(t, apitypes.CreateMcpServerRequest{
		Name: "Draft Helper", Transport: "stdio", Command: "echo",
		AcknowledgeProcessExecution: true,
	}), s.sessionCookie())
	if rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "Only HTTP servers support sign-in") {
		t.Fatalf("stdio draft = %d %s; want the transport refusal", rec.Code, rec.Body.String())
	}
	if n := s.attemptCount(); n != 0 {
		t.Fatalf("a refused draft left %d attempts", n)
	}
}

// The Add dialog's prefill carries a blank Authorization line: it is
// dropped so an unchanged form connects.
func TestOAuthPrepareDraftDropsABlankAuthorization(t *testing.T) {
	s := newOAuthStack(t, nil)
	yes := true
	rec := s.request(http.MethodPost, "/mcp/oauth/prepare", draftPrepareBody(t, apitypes.CreateMcpServerRequest{
		Name: "Draft Helper", URL: s.mcp.URL,
		Headers:             map[string]string{"Authorization": ""},
		AllowPrivateNetwork: &yes, AllowPlaintext: &yes,
	}), s.sessionCookie())
	if rec.Code != http.StatusOK {
		t.Fatalf("blank-Authorization draft = %d %s", rec.Code, rec.Body.String())
	}
	var resp apitypes.PrepareOAuthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.AttemptID == "" || resp.AuthorizeURL == "" {
		t.Fatalf("draft preparation = %+v; want an authorization URL", resp)
	}
}

// A dialog draft carries the create request shape, so prepare reads it
// with create's body bound: a draft larger than the small OAuth control
// bound still opens a sign-in attempt.
func TestOAuthPrepareDraftUsesTheCreateBodyLimit(t *testing.T) {
	s := newOAuthStack(t, nil)
	yes := true
	body := draftPrepareBody(t, apitypes.CreateMcpServerRequest{
		Name: "Draft Helper", URL: s.mcp.URL,
		Headers:             map[string]string{"X-Pad": strings.Repeat("x", 5<<10)},
		AllowPrivateNetwork: &yes, AllowPlaintext: &yes,
	})
	if len(body) <= maxOAuthBody {
		t.Fatalf("fixture body is %d bytes, want over the OAuth control bound", len(body))
	}
	rec := s.request(http.MethodPost, "/mcp/oauth/prepare", body, s.sessionCookie())
	if rec.Code != http.StatusOK {
		t.Fatalf("large draft = %d %s", rec.Code, rec.Body.String())
	}
}

// A filled Authorization header competes with the managed grant: refused
// before any provider contact.
func TestOAuthPrepareDraftRejectsAFilledAuthorization(t *testing.T) {
	s := newOAuthStack(t, nil)
	yes := true
	rec := s.request(http.MethodPost, "/mcp/oauth/prepare", draftPrepareBody(t, apitypes.CreateMcpServerRequest{
		Name: "Draft Helper", URL: s.mcp.URL,
		Headers:             map[string]string{"Authorization": "Bearer x"},
		AllowPrivateNetwork: &yes, AllowPlaintext: &yes,
	}), s.sessionCookie())
	if rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "The sign-in manages the Authorization header; remove it from the request.") {
		t.Fatalf("filled-Authorization draft = %d %s", rec.Code, rec.Body.String())
	}
	if reqs := s.as.Requests(); len(reqs) != 0 {
		t.Fatalf("a refused draft contacted the provider: %+v", reqs)
	}
}

// The draft is validated as a create is: a bad endpoint answers the
// config's own message, a taken prefix answers the one 409 body.
func TestOAuthPrepareDraftValidatesShape(t *testing.T) {
	s := newOAuthStack(t, nil)
	yes := true
	rec := s.request(http.MethodPost, "/mcp/oauth/prepare", draftPrepareBody(t, apitypes.CreateMcpServerRequest{
		Name: "Draft Helper", URL: "ftp://x.example/mcp",
		AllowPrivateNetwork: &yes, AllowPlaintext: &yes,
	}), s.sessionCookie())
	if rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "streamable HTTP endpoint must be an http(s) url") {
		t.Fatalf("bad-url draft = %d %s", rec.Code, rec.Body.String())
	}

	testdb.SeedMcpServer(t, s.sqlDB, "Fixture.Remote", s.mcp.URL)
	rec = s.request(http.MethodPost, "/mcp/oauth/prepare", draftPrepareBody(t, apitypes.CreateMcpServerRequest{
		Name: "Fixture Remote", URL: s.mcp.URL,
		AllowPrivateNetwork: &yes, AllowPlaintext: &yes,
	}), s.sessionCookie())
	want := `{"message":"Another server already uses the tool prefix \"Fixture_Remote\". Change the name."}`
	if rec.Code != http.StatusConflict || body(rec) != want {
		t.Fatalf("taken-prefix draft = %d %s, want 409 %s", rec.Code, rec.Body.String(), want)
	}
	if s.attemptCount() != 0 || len(s.as.Requests()) != 0 || s.mcp.Calls() != 0 {
		t.Fatalf("taken-prefix draft had side effects: attempts %d provider %d server %d",
			s.attemptCount(), len(s.as.Requests()), s.mcp.Calls())
	}
}

// An unusable draft catalog entry answers as create does: a missing
// entry 400 with the catalog-gone message, another lookup failure 502.
func TestOAuthPrepareDraftCatalogErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
		want string
	}{
		{"missing", catalog.ErrNotExist, http.StatusBadRequest,
			`{"message":"That plugin is no longer available in the catalog"}`},
		{"unavailable", errors.New("registry down"), http.StatusBadGateway,
			`{"message":"Catalog unavailable"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newOAuthStack(t, func(cfg *mcpauth.Config) {
				cfg.Catalog = failingCatalog{inner: cfg.Catalog, err: tc.err}
			})
			yes := true
			rec := s.request(http.MethodPost, "/mcp/oauth/prepare", draftPrepareBody(t, apitypes.CreateMcpServerRequest{
				Name: "Draft Helper", CatalogName: "io.github.missing/entry",
				URL: s.mcp.URL, AllowPrivateNetwork: &yes, AllowPlaintext: &yes,
			}), s.sessionCookie())
			if rec.Code != tc.code || body(rec) != tc.want {
				t.Fatalf("draft catalog error = %d %s, want %d %s", rec.Code, body(rec), tc.code, tc.want)
			}
			if s.attemptCount() != 0 {
				t.Fatalf("refused draft left %d attempts", s.attemptCount())
			}
		})
	}
}

// A whitespace-only draft catalogName names no catalog entry: a
// provider failure gets the generic provider message, not the
// catalog-specific one.
func TestOAuthPrepareDraftWhitespaceCatalogNameIsManual(t *testing.T) {
	s := newOAuthStack(t, nil, oauthtest.WithMetadataVariant(func(doc map[string]any) {
		doc["registration_endpoint"] = "https://127.0.0.1:1/register"
	}))
	yes := true
	rec := s.request(http.MethodPost, "/mcp/oauth/prepare", draftPrepareBody(t, apitypes.CreateMcpServerRequest{
		Name: "Draft Helper", CatalogName: "   ", URL: s.mcp.URL,
		AllowPrivateNetwork: &yes, AllowPlaintext: &yes,
	}), s.sessionCookie())
	if rec.Code != http.StatusBadGateway ||
		!strings.Contains(rec.Body.String(), "could not be reached or refused the request") ||
		strings.Contains(rec.Body.String(), "cannot sign in to this provider automatically") {
		t.Fatalf("whitespace catalogName draft = %d %s; want the generic provider message",
			rec.Code, rec.Body.String())
	}
}

// A catalog entry whose provider cannot be reached — here its
// registration endpoint is dead — gets one answer for every such
// failure, because the catalog is fetched and ava cannot know which
// providers cooperate. An installed server keeps the specific provider
// message: its address was chosen by hand.
func TestOAuthCatalogProviderFailureHasOneMessage(t *testing.T) {
	s := newOAuthStack(t, nil, oauthtest.WithMetadataVariant(func(doc map[string]any) {
		doc["registration_endpoint"] = "https://127.0.0.1:1/register"
	}))
	rec := s.request(http.MethodPost, "/mcp/oauth/prepare", catalogTarget, s.sessionCookie())
	if rec.Code != http.StatusBadGateway ||
		!strings.Contains(rec.Body.String(), "ava cannot sign in to this provider automatically") {
		t.Fatalf("catalog prepare over a failing provider = %d %s; want 502 with the one message", rec.Code, rec.Body.String())
	}
	helperID := s.seedServer("Helper", s.mcp.URL)
	rec = s.request(http.MethodPost, "/mcp/oauth/prepare", serverTarget(helperID), s.sessionCookie())
	if rec.Code != http.StatusBadGateway ||
		!strings.Contains(rec.Body.String(), "could not be reached or refused the request") {
		t.Fatalf("server prepare over a failing provider = %d %s; want the specific provider message", rec.Code, rec.Body.String())
	}
}

// A registration the provider refuses — its answer is not a client
// ava can use — opens the advanced setup dialog instead of a dead end,
// for a catalog entry and for an installed server.
func TestOAuthRegistrationRefusalOpensSetup(t *testing.T) {
	s := newOAuthStack(t, nil, oauthtest.WithRegistrationRefused(), oauthtest.WithStaticClient("app-1", "s3cr3t-value"))
	p := s.prepare(catalogTarget)
	if p.Setup == nil || p.AuthorizeURL != "" {
		t.Fatalf("catalog preparation = %+v; want advanced setup after a refused registration", p.PrepareOAuthResponse)
	}
	helperID := s.seedServer("Helper", s.mcp.URL)
	if p = s.prepare(serverTarget(helperID)); p.Setup == nil || p.AuthorizeURL != "" {
		t.Fatalf("server preparation = %+v; want advanced setup after a refused registration", p.PrepareOAuthResponse)
	}
}

// A catalog entry whose endpoint never answers with OAuth — down, or
// simply without it — gets the same one answer; an installed server
// keeps the specific message, because its address was chosen by hand.
func TestOAuthCatalogNoOAuthHasOneMessage(t *testing.T) {
	plain := mcptest.Start(t)
	s := newOAuthStack(t, func(cfg *mcpauth.Config) {
		cfg.Catalog = oauthCatalog{url: plain.URL}
	})
	rec := s.request(http.MethodPost, "/mcp/oauth/prepare", catalogTarget, s.sessionCookie())
	if rec.Code != http.StatusBadGateway ||
		!strings.Contains(rec.Body.String(), "ava cannot sign in to this provider automatically") {
		t.Fatalf("catalog prepare over an endpoint without OAuth = %d %s; want 502 with the one message", rec.Code, rec.Body.String())
	}
	helperID := s.seedServer("Helper", plain.URL)
	rec = s.request(http.MethodPost, "/mcp/oauth/prepare", serverTarget(helperID), s.sessionCookie())
	if rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "does not advertise OAuth sign-in") {
		t.Fatalf("server prepare over an endpoint without OAuth = %d %s; want the specific message", rec.Code, rec.Body.String())
	}
}

// A provider without registration: prepare answers the callback to
// register, start seals the supplied client, and the sign-in completes
// with it — the secret never echoed.
func TestOAuthAdvancedSetupFlow(t *testing.T) {
	s := newOAuthStack(t, nil, oauthtest.WithoutRegistration(), oauthtest.WithStaticClient("app-1", "s3cr3t-value"))
	helperID := s.seedServer("Helper", s.mcp.URL)
	p := s.prepare(serverTarget(helperID))
	if p.Setup == nil || p.AuthorizeURL != "" ||
		p.Setup.CallbackURL != oauthOrigin+"/api/mcp/oauth/callback" || p.Setup.Issuer != s.as.URL {
		t.Fatalf("preparation = %+v; want advanced setup with the exact callback", p.PrepareOAuthResponse)
	}
	rec := s.request(http.MethodPost, "/mcp/oauth/attempts/"+p.AttemptID+"/start",
		`{"clientId":"app-1","clientSecret":"s3cr3t-value"}`, s.sessionCookie())
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "s3cr3t-value") {
		t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
	}
	var started apitypes.StartOAuthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || started.AuthorizeURL == "" {
		t.Fatalf("start answer = %s", rec.Body.String())
	}
	p.AuthorizeURL = started.AuthorizeURL
	id := s.connect(p)
	row := s.row(id)
	cred, err := s.grants.Load(s.ctx, id)
	if err != nil || row.AuthMode != mcp.AuthModeOAuth || cred.Client.ClientID != "app-1" {
		t.Fatalf("advanced-setup install err=%v row=%+v", err, row)
	}
	for _, r := range s.as.Requests() {
		if r.Path == "/register" {
			t.Fatal("a provider without registration was asked to register")
		}
	}
}

// A static Authorization header yields to the managed grant only when
// the sign-in succeeds, and every other static header stays.
func TestOAuthReplacesStaticAuthorizationHeader(t *testing.T) {
	s := newOAuthStack(t, nil)
	legacyID := s.seedServer("Legacy", s.mcp.URL)
	headers := map[string]string{"Authorization": "Bearer old-static", "X-Keep": "v1"}
	if err := sealSecrets(s.ctx, s.vault, legacyID, mcpserver.Secrets{Headers: headers}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sqlDB.Exec(`UPDATE mcp_servers SET header_keys = ? WHERE id = ?`,
		mcpserver.HeaderKeys(headers), legacyID); err != nil {
		t.Fatal(err)
	}

	p := s.prepare(serverTarget(legacyID))
	s.connect(p)
	row := s.row(legacyID)
	keys, err := mcpserver.DecodeStrings(row.HeaderKeys)
	if err != nil || row.AuthMode != mcp.AuthModeOAuth || len(keys) != 1 || keys[0] != "X-Keep" {
		t.Fatalf("row after the sign-in: keys=%v err=%v auth=%q", keys, err, row.AuthMode)
	}
	static, err := mcpserver.ConfigStatic(s.ctx, row, s.vault)
	if err != nil || static.Headers["X-Keep"] != "v1" || static.Headers["Authorization"] != "" {
		t.Fatalf("static headers after the sign-in = %v, %v", static.Headers, err)
	}
	if _, err := s.grants.Load(s.ctx, legacyID); err != nil {
		t.Fatalf("grant err=%v", err)
	}
	// The server never saw the old static credential again.
	if got := s.mcp.Header("Authorization"); got == "Bearer old-static" || !strings.HasPrefix(got, "Bearer ") {
		t.Fatalf("the server saw %q", got)
	}
}

// Editing an oauth server's destination verifies with static
// credentials alone and switches it to manual on success; a failed
// check leaves the grant and the row as they were.
func TestOAuthEditSwitchesToManualAndFailedEditKeepsGrant(t *testing.T) {
	s := newOAuthStack(t, nil)
	id := s.connect(s.prepare(catalogTarget))
	before := s.row(id)
	plain := mcptest.Start(t)
	dead := `{"url":"http://127.0.0.1:1/mcp","allowPrivateNetwork":true,"allowPlaintext":true,` +
		`"headers":{"Authorization":"Bearer static"}}`
	if rec := s.request(http.MethodPatch, "/mcp/servers/"+id, dead, s.sessionCookie()); rec.Code != http.StatusBadRequest {
		t.Fatalf("edit to an unreachable destination = %d %s; want 400", rec.Code, rec.Body.String())
	}
	if after := s.row(id); after.AuthMode != mcp.AuthModeOAuth || after.OauthGeneration != before.OauthGeneration || after.Url.String != before.Url.String {
		t.Fatalf("a failed edit changed the row: %+v", after)
	}
	if _, err := s.grants.Load(s.ctx, id); err != nil {
		t.Fatalf("a failed edit removed the grant: %v", err)
	}

	live := `{"url":` + strconvQuote(plain.URL) + `,"allowPrivateNetwork":true,"allowPlaintext":true,` +
		`"headers":{"Authorization":"Bearer static"}}`
	if rec := s.request(http.MethodPatch, "/mcp/servers/"+id, live, s.sessionCookie()); rec.Code != http.StatusOK {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body.String())
	}
	after := s.row(id)
	if after.AuthMode != mcp.AuthModeManual || after.OauthGeneration != "" || after.Url.String != plain.URL {
		t.Fatalf("row after the edit = %+v; want manual on the new destination", after)
	}
	if _, err := s.grants.Load(s.ctx, id); !errors.Is(err, mcpauth.ErrNoGrant) {
		t.Fatalf("grant after switching to manual: %v", err)
	}
	if src, _, err := s.grants.Resolve(s.ctx, after); err != nil || src != nil {
		t.Fatalf("a manual row still resolved a grant: %v", err)
	}
	if got := plain.Header("Authorization"); got != "Bearer static" {
		t.Fatalf("the new destination saw %q; want the static header only", got)
	}
}

// An expiring token is refreshed through the live connection, once,
// and the server sees the replacement.
func TestOAuthRefreshThroughTheLiveConnection(t *testing.T) {
	s := newOAuthStack(t, nil, oauthtest.WithTokenLifetime(time.Hour))
	id := s.connect(s.prepare(catalogTarget))
	client, live := s.manager.Get(id)
	if !live {
		t.Fatal("no live client")
	}
	inv, ok := client.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo tool not live")
	}
	s.clock.Advance(time.Hour)
	out, err := inv.InvokableRun(s.ctx, `{"text":"after refresh"}`)
	if err != nil || out != "after refresh" {
		t.Fatalf("call after expiry = %q, %v", out, err)
	}
	tokens := s.as.AccessTokens()
	if s.as.RefreshCount() != 1 || len(tokens) < 2 {
		t.Fatalf("refreshes = %d, tokens issued = %d", s.as.RefreshCount(), len(tokens))
	}
	if got := s.mcp.Header("Authorization"); got != "Bearer "+tokens[len(tokens)-1] {
		t.Fatalf("the server saw %q; want the refreshed token", got)
	}
	stored, err := s.grants.Load(s.ctx, id)
	if err != nil || stored.AccessToken != tokens[len(tokens)-1] {
		t.Fatalf("refreshed credential not persisted: %v", err)
	}
	// The redaction view shared by the clients and runs was built
	// before the refresh and still knows the retired token.
	_, set, err := s.grants.Resolve(s.ctx, s.row(id))
	if err != nil {
		t.Fatal(err)
	}
	redaction := security.NewScrubber(nil)
	redaction.Watch(set)
	for _, value := range tokens {
		if got, _ := redaction.ScrubString("Bearer " + value); strings.Contains(got, value) {
			t.Fatalf("a token of this generation escaped the live redaction set: %q", got)
		}
	}
}

// Deleting a server removes its grant and any sign-in pending for it;
// a re-install of the same name starts from nothing.
func TestOAuthDeleteRemovesGrantAndPendingAttempts(t *testing.T) {
	s := newOAuthStack(t, nil)
	id := s.connect(s.prepare(catalogTarget))
	pending := s.prepare(serverTarget(id))
	if _, err := s.queries.GetMcpOAuthAttempt(s.ctx, pending.AttemptID); err != nil {
		t.Fatal(err)
	}
	if rec := s.request(http.MethodDelete, "/mcp/servers/"+id, "", s.sessionCookie()); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.grants.Load(s.ctx, id); !errors.Is(err, mcpauth.ErrNoGrant) {
		t.Fatalf("grant survived deletion: %v", err)
	}
	if _, err := s.queries.GetMcpOAuthAttempt(s.ctx, pending.AttemptID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a pending sign-in outlived its server: %v", err)
	}
	if _, _, err := s.vault.Get(s.ctx, vault.NameRuntime, mcpauth.GrantEntryName(id)); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("sealed grant survived deletion: %v", err)
	}
	// The same name installs fresh under a new id: a new generation,
	// nothing inherited.
	again := s.connect(s.prepare(catalogTarget))
	if again == id {
		t.Fatal("a re-install reused the deleted server's id")
	}
	fresh, err := s.grants.Load(s.ctx, again)
	if err != nil || fresh.Generation == "" {
		t.Fatalf("fresh install err=%v", err)
	}
}

// Static headers an operator edits while a sign-in is pending are kept:
// the completed sign-in replaces only the grant and the Authorization
// header, never the headers as they were at prepare.
func TestOAuthReauthorizationKeepsHeadersEditedDuringSignIn(t *testing.T) {
	s := newOAuthStack(t, nil)
	helperID := s.seedServer("Helper", s.mcp.URL)
	id := s.connect(s.prepare(serverTarget(helperID)))
	pending := s.prepare(serverTarget(id))
	rec := s.request(http.MethodPatch, "/mcp/servers/"+id, `{"headers":{"X-Edit":"during-sign-in"}}`, s.sessionCookie())
	if rec.Code != http.StatusOK {
		t.Fatalf("header edit during the sign-in = %d %s", rec.Code, rec.Body.String())
	}
	s.connect(pending)
	static, err := mcpserver.ConfigStatic(s.ctx, s.row(id), s.vault)
	if err != nil || static.Headers["X-Edit"] != "during-sign-in" || static.Headers["Authorization"] != "" {
		t.Fatalf("static headers after the sign-in = %v, %v", static.Headers, err)
	}
}

// An oauth row whose grant is lost stays editable: an edit that moves
// the destination verifies with static credentials and repairs the row.
func TestOAuthLostGrantIsRepairedByAnEdit(t *testing.T) {
	s := newOAuthStack(t, nil)
	id := s.connect(s.prepare(catalogTarget))
	if _, err := s.sqlDB.Exec(`DELETE FROM vault_entries WHERE vault = 'runtime' AND name = ?`, mcpauth.GrantEntryName(id)); err != nil {
		t.Fatal(err)
	}
	s.grants.Retire(id)
	plain := mcptest.Start(t)
	edit := `{"url":` + strconvQuote(plain.URL) + `,"allowPrivateNetwork":true,"allowPlaintext":true,` +
		`"headers":{"Authorization":"Bearer static"}}`
	if rec := s.request(http.MethodPatch, "/mcp/servers/"+id, edit, s.sessionCookie()); rec.Code != http.StatusOK {
		t.Fatalf("repairing edit = %d %s", rec.Code, rec.Body.String())
	}
	if row := s.row(id); row.AuthMode != mcp.AuthModeManual || row.Url.String != plain.URL {
		t.Fatalf("row after the repairing edit = %+v", row)
	}
}

// A manual cutover that lost its race answers a conflict and records no
// publish failure: the row moved on, and a switch riding the same patch
// does not move with it.
func TestOAuthManualCutoverConflictLeavesTheRowAlone(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enabled     int64
		patch       string
		wantEnabled int64
	}{
		{"enabling", 0, `{"authMode":"manual","enabled":true}`, 0},
		{"disabling", 1, `{"authMode":"manual","enabled":false}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newOAuthStack(t, nil)
			plain := mcptest.Start(t, mcptest.WithDelay(300*time.Millisecond))
			helperID := s.seedServer("Helper", plain.URL)
			if _, err := s.sqlDB.Exec(
				`UPDATE mcp_servers SET enabled = ?, auth_mode = 'oauth', oauth_generation = 'gen-1' WHERE id = ?`,
				tc.enabled, helperID); err != nil {
				t.Fatal(err)
			}

			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- s.request(http.MethodPatch, "/mcp/servers/"+helperID, tc.patch, s.sessionCookie())
			}()
			time.Sleep(50 * time.Millisecond) // inside the delayed verification
			if _, err := s.sqlDB.Exec(
				`UPDATE mcp_servers SET oauth_generation = 'gen-2' WHERE id = ?`, helperID); err != nil {
				t.Fatal(err)
			}

			rec := <-done
			if rec.Code != http.StatusConflict {
				t.Fatalf("stale cutover = %d %s, want 409", rec.Code, rec.Body.String())
			}
			row := s.row(helperID)
			if row.AuthMode != mcp.AuthModeOAuth || row.OauthGeneration != "gen-2" || row.Enabled != tc.wantEnabled {
				t.Fatalf("row after the refused cutover = %+v", row)
			}
			if row.LastError.Valid && row.LastError.String != "" {
				t.Fatalf("a conflict recorded a publish failure: %q", row.LastError.String)
			}
		})
	}
}

// strconvQuote quotes a URL for a JSON body.
func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// attemptState unseals the pending attempt's state, which the browser
// only ever sees in the provider URL.
func (s *oauthStack) attemptState(id string) string {
	s.t.Helper()
	blob, _, err := s.vault.Get(s.ctx, vault.NameRuntime, "mcp-oauth-attempt/"+id)
	if err != nil {
		s.t.Fatalf("unseal attempt %q: %v", id, err)
	}
	var payload mcpauth.AttemptPayload
	if err := json.Unmarshal(blob, &payload); err != nil {
		s.t.Fatal(err)
	}
	return payload.State
}

// The callback exception is exactly GET: HEAD is refused before the
// handler, and every other method stays behind the session guard.
func TestOAuthCallbackMethodVariants(t *testing.T) {
	s := newOAuthStack(t, nil)
	if rec := s.request(http.MethodHead, "/mcp/oauth/callback?state=x&code=c", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("HEAD callback = %d, want 405", rec.Code)
	}
	if rec := s.request(http.MethodPost, "/mcp/oauth/callback?state=x&code=c", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST callback = %d, want the session guard's 401", rec.Code)
	}
	if s.serverCount() != 0 {
		t.Fatal("a method variant installed a server")
	}
}

// Duplicate security-sensitive parameters are refused instead of
// picking an arbitrary occurrence.
func TestOAuthCallbackRejectsDuplicateParameters(t *testing.T) {
	s := newOAuthStack(t, nil)
	p := s.prepare(catalogTarget)
	u, err := url.Parse(s.as.Consent(t, p.AuthorizeURL))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Add("state", "duplicate")
	u.RawQuery = q.Encode()
	if rec := s.callback(u.String(), p.binding); rec.Code != http.StatusBadRequest {
		t.Fatalf("duplicate state = %d %q; want the static failure page", rec.Code, rec.Body.String())
	}
	if s.serverCount() != 0 {
		t.Fatal("a duplicate parameter installed a server")
	}
	if _, err := s.queries.GetMcpOAuthAttempt(s.ctx, p.AttemptID); err != nil {
		t.Fatalf("the attempt was consumed by a refused request: %v", err)
	}
}

// Prepare must start from the page's own address: a missing, null,
// aliased or malformed Origin is refused before any provider contact.
func TestOAuthPrepareRequiresAnExactOrigin(t *testing.T) {
	s := newOAuthStack(t, nil)
	for _, origin := range []string{
		"", "null", "https://alias.example",
		"http://127.0.0.1:8081", "http://127.0.0.1:8080/",
		"http://127.0.0.1:8080,http://other.example",
	} {
		rec := s.requestOrigin(http.MethodPost, "/mcp/oauth/prepare", origin, catalogTarget, s.sessionCookie())
		if rec.Code != http.StatusForbidden {
			t.Fatalf("prepare with origin %q = %d, want 403", origin, rec.Code)
		}
	}
	// A duplicate Origin header is as untrusted as a missing one.
	req := httptest.NewRequest(http.MethodPost, "/mcp/oauth/prepare", strings.NewReader(catalogTarget))
	req.Host = oauthHost
	req.Header.Add("Origin", oauthOrigin)
	req.Header.Add("Origin", oauthOrigin)
	req.AddCookie(s.sessionCookie())
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("prepare with duplicate Origin = %d, want 403", rec.Code)
	}
	if hits := len(s.as.Requests()); hits != 0 || s.mcp.Calls() != 0 {
		t.Fatalf("a refused origin reached the provider (%d) or the server (%d)", hits, s.mcp.Calls())
	}
	if got := s.attemptCount(); got != 0 {
		t.Fatalf("a refused origin left %d attempt(s)", got)
	}
}

// A malformed request authority is refused even when the Origin looks
// well formed.
func TestOAuthPrepareRejectsAMalformedRequestHost(t *testing.T) {
	s := newOAuthStack(t, nil)
	for _, host := range []string{
		"", "127.0.0.1:", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:abc",
		"[::1", "a.example.com,b.example.com", "127.0.0.1:8080/x",
	} {
		rec := s.requestHost(http.MethodPost, host, "/mcp/oauth/prepare", oauthOrigin, catalogTarget, s.sessionCookie())
		if rec.Code != http.StatusForbidden {
			t.Fatalf("prepare with request host %q = %d, want 403", host, rec.Code)
		}
	}
	if hits := len(s.as.Requests()); hits != 0 || s.mcp.Calls() != 0 {
		t.Fatalf("a refused request host reached the provider (%d) or the server (%d)", hits, s.mcp.Calls())
	}
	if got := s.attemptCount(); got != 0 {
		t.Fatalf("a refused request host left %d attempt(s)", got)
	}
}

// A plain-HTTP origin is refused when the listener is serving TLS
// itself, so the callback can never be downgraded.
func TestOAuthPrepareRequiresHTTPSOnADirectTLSListener(t *testing.T) {
	s := newOAuthStack(t, nil)
	req := httptest.NewRequest(http.MethodPost, "/mcp/oauth/prepare", strings.NewReader(catalogTarget))
	req.Host = oauthHost
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", oauthOrigin)
	req.AddCookie(s.sessionCookie())
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("an http origin on a TLS listener = %d, want 403", rec.Code)
	}
	if hits := len(s.as.Requests()); hits != 0 || s.mcp.Calls() != 0 {
		t.Fatalf("a rejected TLS origin reached the provider (%d) or the server (%d)", hits, s.mcp.Calls())
	}
	if got := s.attemptCount(); got != 0 {
		t.Fatalf("a rejected TLS origin left %d attempt(s)", got)
	}
}

// Start refuses the same untrusted browser contexts as Prepare before
// it looks at the attempt or any client input.
func TestOAuthStartRefusesUntrustedContext(t *testing.T) {
	s := newOAuthStack(t, nil)
	const start = "/mcp/oauth/attempts/abcdefghijklmnop/start"
	const body = `{"clientId":"x"}`
	for _, tc := range []struct {
		name   string
		host   string
		origin string
	}{
		{"missing origin", oauthHost, ""},
		{"null origin", oauthHost, "null"},
		{"malformed origin", oauthHost, oauthOrigin + "/"},
		{"origin on another port", oauthHost, "http://127.0.0.1:8081"},
		{"empty host", "", oauthOrigin},
		{"empty port", "127.0.0.1:", oauthOrigin},
		{"port zero", "127.0.0.1:0", oauthOrigin},
		{"port too high", "127.0.0.1:65536", oauthOrigin},
		{"nonnumeric port", "127.0.0.1:abc", oauthOrigin},
		{"unbalanced bracket", "[::1", oauthOrigin},
		{"comma joined host", "a.example.com,b.example.com", oauthOrigin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := s.requestHost(http.MethodPost, tc.host, start, tc.origin, body, s.sessionCookie())
			if rec.Code != http.StatusForbidden {
				t.Fatalf("start with %s = %d %s; want 403", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
	// A duplicate Origin header is as untrusted as a missing one.
	req := httptest.NewRequest(http.MethodPost, start, strings.NewReader(body))
	req.Host = oauthHost
	req.Header.Add("Origin", oauthOrigin)
	req.Header.Add("Origin", oauthOrigin)
	req.AddCookie(s.sessionCookie())
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("start with duplicate Origin = %d, want 403", rec.Code)
	}
	// An HTTP origin on a directly TLS-served request is refused here too.
	tlsReq := httptest.NewRequest(http.MethodPost, start, strings.NewReader(body))
	tlsReq.Host = oauthHost
	tlsReq.TLS = &tls.ConnectionState{}
	tlsReq.Header.Set("Origin", oauthOrigin)
	tlsReq.AddCookie(s.sessionCookie())
	tlsRec := httptest.NewRecorder()
	s.handler.ServeHTTP(tlsRec, tlsReq)
	if tlsRec.Code != http.StatusForbidden {
		t.Fatalf("start with an http origin on TLS = %d, want 403", tlsRec.Code)
	}
	if len(s.as.Requests()) != 0 || s.mcp.Calls() != 0 {
		t.Fatalf("a refused start contacted the provider (%d) or the server (%d)", len(s.as.Requests()), s.mcp.Calls())
	}
	if got := s.attemptCount(); got != 0 {
		t.Fatalf("a refused start left %d attempt(s)", got)
	}
}

// A page that is at its own address but not on HTTPS is told so: the
// refusal names the missing scheme, not a mismatched origin.
func TestOAuthInsecureOriginAnswersHTTPSRequired(t *testing.T) {
	s := newOAuthStack(t, nil)
	const lanOrigin = "http://192.168.1.5:8080"
	const lanHost = "192.168.1.5:8080"
	for _, tc := range []struct {
		name   string
		target string
		body   string
	}{
		{"prepare", "/mcp/oauth/prepare", catalogTarget},
		{"start", "/mcp/oauth/attempts/abcdefghijklmnop/start", `{"clientId":"x"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := s.requestHost(http.MethodPost, lanHost, tc.target, lanOrigin, tc.body, s.sessionCookie())
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s from a LAN http page = %d %s; want 403", tc.name, rec.Code, rec.Body.String())
			}
			if body := rec.Body.String(); !strings.Contains(body, "Sign-in must use HTTPS") {
				t.Fatalf("%s refusal = %q; want the HTTPS-required message", tc.name, body)
			}
		})
	}
	// A foreign origin keeps the address-mismatch message.
	rec := s.requestOrigin(http.MethodPost, "/mcp/oauth/prepare", "https://alias.example", catalogTarget, s.sessionCookie())
	if rec.Code != http.StatusForbidden ||
		!strings.Contains(rec.Body.String(), "page's own address") ||
		strings.Contains(rec.Body.String(), "must use HTTPS") {
		t.Fatalf("foreign origin refusal = %d %q", rec.Code, rec.Body.String())
	}
	if len(s.as.Requests()) != 0 || s.mcp.Calls() != 0 {
		t.Fatalf("a refused sign-in contacted the provider (%d) or the server (%d)", len(s.as.Requests()), s.mcp.Calls())
	}
}

// Each page gets its own callback: one service, three loopback
// addresses, no process-wide origin.
func TestOAuthPrepareSelectsEachPagesCallback(t *testing.T) {
	s := newOAuthStack(t, nil, oauthtest.WithoutRegistration(), oauthtest.WithStaticClient("app-1", "s3cr3t"))
	helperID := s.seedServer("Helper", s.mcp.URL)
	for _, origin := range []string{oauthOrigin, "http://localhost:8080", "http://[::1]:8080"} {
		host := strings.TrimPrefix(origin, "http://")
		rec := s.requestHost(http.MethodPost, host, "/mcp/oauth/prepare", origin, serverTarget(helperID), s.sessionCookie())
		if rec.Code != http.StatusOK {
			t.Fatalf("prepare at %q = %d %s", origin, rec.Code, rec.Body.String())
		}
		var resp apitypes.PrepareOAuthResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Setup == nil || resp.Setup.CallbackURL != origin+"/api/mcp/oauth/callback" {
			t.Fatalf("prepare at %q = %+v; want its own callback", origin, resp)
		}
	}
}

// The binding cookie is Secure when the page's own callback is HTTPS;
// completion clears the same scoped cookie.
func TestOAuthHTTPSOriginSetsASecureCookie(t *testing.T) {
	const httpsOrigin = "https://127.0.0.1:8080"
	s := newOAuthStack(t, nil)
	rec := s.requestOrigin(http.MethodPost, "/mcp/oauth/prepare", httpsOrigin, catalogTarget, s.sessionCookie())
	if rec.Code != http.StatusOK {
		t.Fatalf("prepare = %d %s", rec.Code, rec.Body.String())
	}
	var resp apitypes.PrepareOAuthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	var binding *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == mcpauth.CallbackCookieName(resp.AttemptID) {
			binding = c
			break
		}
	}
	if binding == nil || !binding.Secure || !binding.HttpOnly ||
		binding.SameSite != http.SameSiteLaxMode || binding.Path != mcpauth.CallbackPath {
		t.Fatalf("binding cookie over https = %+v; want a Secure HttpOnly Lax callback-scoped cookie", binding)
	}
	done := s.consented(prepared{PrepareOAuthResponse: resp, binding: binding}, false)
	if loc := s.redirect(done); loc.Query().Get("oauth") != "connected" {
		t.Fatalf("completed sign-in returned to %s", loc)
	}
	cleared := false
	for _, c := range done.Result().Cookies() {
		if c.Name != binding.Name || c.MaxAge >= 0 {
			continue
		}
		if !c.Secure || c.Path != mcpauth.CallbackPath {
			t.Fatalf("cleared cookie over https = %+v; want the Secure callback-scoped cookie", c)
		}
		cleared = true
	}
	if !cleared {
		t.Fatal("the binding cookie was not cleared")
	}
}

// A setup attempt keeps the address it was prepared for: Start from
// another alias cannot retarget the client or activate the attempt.
func TestOAuthStartBindsThePreparedAddress(t *testing.T) {
	s := newOAuthStack(t, nil, oauthtest.WithoutRegistration(), oauthtest.WithStaticClient("app-1", "s3cr3t"))
	helperID := s.seedServer("Helper", s.mcp.URL)
	p := s.prepare(serverTarget(helperID))
	if p.Setup == nil || p.AuthorizeURL != "" {
		t.Fatalf("preparation = %+v; want advanced setup", p.PrepareOAuthResponse)
	}
	body := `{"clientId":"app-1","clientSecret":"s3cr3t"}`
	// Invalid credentials at the other address still get the binding
	// refusal: the binding is checked before the credentials.
	other := s.requestHost(http.MethodPost, "localhost:8080", "/mcp/oauth/attempts/"+p.AttemptID+"/start",
		"http://localhost:8080", `{"clientId":"wrong","clientSecret":"wrong"}`, s.sessionCookie())
	if other.Code != http.StatusForbidden {
		t.Fatalf("start from another address = %d %s; want the binding refusal before credential handling", other.Code, other.Body.String())
	}
	if row, err := s.queries.GetMcpOAuthAttempt(s.ctx, p.AttemptID); err != nil || row.State != mcpauth.AttemptSetup {
		t.Fatalf("attempt after the refused start = %+v, %v; want it untouched", row, err)
	}
	if ok := s.request(http.MethodPost, "/mcp/oauth/attempts/"+p.AttemptID+"/start", body, s.sessionCookie()); ok.Code != http.StatusOK {
		t.Fatalf("start at the prepared address = %d %s", ok.Code, ok.Body.String())
	}
}

// A provider return must arrive at the authority the attempt
// registered; another alias cannot consume the attempt or its cookie.
func TestOAuthCallbackRequiresTheRegisteredAuthority(t *testing.T) {
	s := newOAuthStack(t, nil)
	p := s.prepare(catalogTarget)
	target := s.as.Consent(t, p.AuthorizeURL)
	for _, host := range []string{
		"localhost:8080", "127.0.0.1:8081", "",
		"127.0.0.1:", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:abc",
		"[::1", "a.example.com,b.example.com",
	} {
		wrong := s.callbackTo(host, target, p.binding)
		if wrong.Code != http.StatusBadRequest || wrong.Header().Get("Location") != "" {
			t.Fatalf("callback at %q = %d %q; want the static failure page", host, wrong.Code, wrong.Header().Get("Location"))
		}
		for _, c := range wrong.Result().Cookies() {
			if c.Name == p.binding.Name {
				t.Fatalf("a %q return changed the binding cookie: %+v", host, c)
			}
		}
		if _, err := s.queries.GetMcpOAuthAttempt(s.ctx, p.AttemptID); err != nil {
			t.Fatalf("a %q return consumed the attempt: %v", host, err)
		}
	}
	if loc := s.redirect(s.callback(target, p.binding)); loc.Query().Get("oauth") != "connected" {
		t.Fatalf("the registered return = %s; want a completed sign-in", loc)
	}
}

// Forwarded headers never move the callback: only the request's own
// Host and the browser's Origin decide where the provider returns.
func TestOAuthIgnoresForwardedHeaders(t *testing.T) {
	s := newOAuthStack(t, nil)
	// The real Host and Origin agree; a forwarded host naming another
	// address is ignored, so the sign-in starts normally.
	req := httptest.NewRequest(http.MethodPost, "/mcp/oauth/prepare", strings.NewReader(catalogTarget))
	req.Host = oauthHost
	req.Header.Set("Origin", oauthOrigin)
	req.Header.Set("X-Forwarded-Host", "evil.example")
	req.Header.Set("Forwarded", "host=evil.example")
	req.AddCookie(s.sessionCookie())
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("prepare with forwarded headers = %d %s; want the real host accepted", rec.Code, rec.Body.String())
	}

	// A forged forwarded host cannot vouch for a foreign Origin.
	before, beforeCalls := len(s.as.Requests()), s.mcp.Calls()
	forged := httptest.NewRequest(http.MethodPost, "/mcp/oauth/prepare", strings.NewReader(catalogTarget))
	forged.Host = oauthHost
	forged.Header.Set("Origin", "https://evil.example")
	forged.Header.Set("X-Forwarded-Host", oauthHost)
	forged.Header.Set("Forwarded", "host="+oauthHost)
	forged.AddCookie(s.sessionCookie())
	forgedRec := httptest.NewRecorder()
	s.handler.ServeHTTP(forgedRec, forged)
	if forgedRec.Code != http.StatusForbidden {
		t.Fatalf("prepare with a forged forwarded host = %d %s; want 403", forgedRec.Code, forgedRec.Body.String())
	}
	if len(s.as.Requests()) != before || s.mcp.Calls() != beforeCalls {
		t.Fatal("a refused prepare contacted the provider or the server")
	}

	// The provider return is not redirected by forwarded headers either.
	p := s.prepare(catalogTarget)
	target := s.as.Consent(t, p.AuthorizeURL)
	returnURL, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	returnURL.Path = strings.TrimPrefix(returnURL.Path, "/api")
	callbackAt := func(host string) *httptest.ResponseRecorder {
		cb := httptest.NewRequest(http.MethodGet, returnURL.RequestURI(), nil)
		cb.Host = host
		cb.Header.Set("X-Forwarded-Host", oauthHost)
		cb.Header.Set("Forwarded", "host="+oauthHost)
		cb.AddCookie(p.binding)
		r := httptest.NewRecorder()
		s.handler.ServeHTTP(r, cb)
		return r
	}
	wrong := callbackAt("127.0.0.1:8081")
	if wrong.Code != http.StatusBadRequest || wrong.Header().Get("Location") != "" {
		t.Fatalf("callback with a forged forwarded host = %d %q; want the static failure page", wrong.Code, wrong.Header().Get("Location"))
	}
	if _, err := s.queries.GetMcpOAuthAttempt(s.ctx, p.AttemptID); err != nil {
		t.Fatalf("a forged forwarded return consumed the attempt: %v", err)
	}
	if loc := s.redirect(callbackAt(oauthHost)); loc.Query().Get("oauth") != "connected" {
		t.Fatalf("the registered return = %s; want a completed sign-in", loc)
	}
}

// Two sign-ins prepared at once keep their own authorities: each
// authorize URL carries its page's callback, and each return completes
// its own attempt. No state shared between sign-ins decides either
// callback. The returns complete one after the other: two commits that
// read and then write the same SQLite file do not overlap
// (SQLITE_BUSY).
func TestOAuthConcurrentAttemptsKeepTheirAuthorities(t *testing.T) {
	s := newOAuthStack(t, nil)
	aID := s.seedServer("Helper A", s.mcp.URL)
	bID := s.seedServer("Helper B", s.mcp.URL)
	pages := []struct {
		server, host, origin, callback string
	}{
		{aID, oauthHost, oauthOrigin, oauthOrigin + "/api/mcp/oauth/callback"},
		{bID, "localhost:8080", "http://localhost:8080", "http://localhost:8080/api/mcp/oauth/callback"},
	}
	// Both preparations leave from the same starting gun.
	opens := make([]*httptest.ResponseRecorder, len(pages))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range pages {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			opens[i] = s.requestHost(http.MethodPost, pages[i].host, "/mcp/oauth/prepare", pages[i].origin,
				serverTarget(pages[i].server), s.sessionCookie())
		}()
	}
	close(start)
	wg.Wait()
	for i, open := range opens {
		p := s.answer(open)
		if p.Setup != nil || p.AuthorizeURL == "" {
			t.Fatalf("%s preparation = %+v; want an authorization URL", pages[i].server, p.PrepareOAuthResponse)
		}
		u, err := url.Parse(p.AuthorizeURL)
		if err != nil {
			t.Fatal(err)
		}
		if got := u.Query().Get("redirect_uri"); got != pages[i].callback {
			t.Fatalf("%s authorize redirect_uri = %q, want %q", pages[i].server, got, pages[i].callback)
		}
		if loc := s.redirect(s.consented(p, false)); loc.Query().Get("oauth") != "connected" {
			t.Fatalf("%s return = %s; want a completion", pages[i].server, loc)
		}
	}
	for _, p := range pages {
		if _, err := s.grants.Load(s.ctx, p.server); err != nil {
			t.Fatalf("grant after the %s sign-in: %v", p.server, err)
		}
	}
}

// A setup attempt that never issued an authorization URL cannot be
// completed by a callback.
func TestOAuthCallbackOnASetupAttemptFails(t *testing.T) {
	s := newOAuthStack(t, nil, oauthtest.WithoutRegistration())
	p := s.prepare(catalogTarget)
	if p.Setup == nil || p.AuthorizeURL != "" {
		t.Fatalf("preparation = %+v; want advanced setup", p.PrepareOAuthResponse)
	}
	target := "/mcp/oauth/callback?state=" + url.QueryEscape(s.attemptState(p.AttemptID)) + "&code=c"
	rec := s.callback(target, p.binding)
	if rec.Code == http.StatusSeeOther && rec.Header().Get("Location") == "" {
		t.Fatalf("callback on a setup attempt redirected nowhere: %q", rec.Body.String())
	}
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusSeeOther {
		t.Fatalf("callback on a setup attempt = %d %q; want a refusal", rec.Code, rec.Body.String())
	}
	if s.serverCount() != 0 {
		t.Fatal("a setup attempt installed a server")
	}
	if row, err := s.queries.GetMcpOAuthAttempt(s.ctx, p.AttemptID); err != nil || row.State != mcpauth.AttemptSetup {
		t.Fatalf("setup attempt = %+v, %v; want it untouched", row, err)
	}
}

// A destination edit that commits during the sign-in fails the cutover
// with a target_changed outcome; the operator's edit and row survive.
func TestOAuthCallbackAfterATargetMoveReturnsTargetChanged(t *testing.T) {
	s := newOAuthStack(t, nil)
	helperID := s.seedServer("Helper", s.mcp.URL)
	p := s.prepare(serverTarget(helperID))
	if _, err := s.sqlDB.Exec(`UPDATE mcp_servers SET url = ? WHERE id = ?`, s.mcp.URL+"/moved", helperID); err != nil {
		t.Fatal(err)
	}
	loc := s.redirect(s.consented(p, false))
	if got := loc.Query().Get("oauth_error"); got != mcpauth.ReasonTargetChanged {
		t.Fatalf("callback after a target move = %q, want %q", got, mcpauth.ReasonTargetChanged)
	}
	row := s.row(helperID)
	if row.AuthMode != mcp.AuthModeManual || row.Url.String != s.mcp.URL+"/moved" {
		t.Fatalf("row after the refused cutover = %+v", row)
	}
	if _, err := s.grants.Load(s.ctx, helperID); err == nil {
		t.Fatal("the refused cutover sealed a grant")
	}
}

// A prefix collision that appears after consent is a conflict at
// commit: no automatic suffix, no second row.
func TestOAuthCommitRejectsAPrefixCollision(t *testing.T) {
	s := newOAuthStack(t, nil)
	p := s.prepare(catalogTarget)
	testdb.SeedMcpServer(t, s.sqlDB, "Fixture Remote", s.mcp.URL)
	loc := s.redirect(s.consented(p, false))
	if got := loc.Query().Get("oauth_error"); got != mcpauth.ReasonConflict {
		t.Fatalf("collision outcome = %q, want %q", got, mcpauth.ReasonConflict)
	}
	if s.serverCount() != 1 {
		t.Fatalf("servers after the refused install = %d, want the seeded row alone", s.serverCount())
	}
}

// A catalog entry's own name is the install name, as given: punctuation
// and slashes included, with the prefix generated from it.
func TestOAuthConnectUsesTheCatalogNameAsGiven(t *testing.T) {
	s := newOAuthStack(t, func(cfg *mcpauth.Config) {
		cfg.Catalog = titledCatalog{inner: cfg.Catalog, title: "Stripe (EU) / v2"}
	})
	p := s.prepare(catalogTarget)
	row := s.row(s.connect(p))
	if row.Name != "Stripe (EU) / v2" || row.ToolPrefix != "Stripe_EU_v2" {
		t.Fatalf("installed row = %q/%q, want the catalog name as given", row.Name, row.ToolPrefix)
	}
}

// A catalog name that breaks the server name rule is refused before any
// sign-in work: 400 with the rule's message, no attempt.
func TestOAuthPrepareRefusesABrokenCatalogName(t *testing.T) {
	s := newOAuthStack(t, func(cfg *mcpauth.Config) {
		cfg.Catalog = titledCatalog{inner: cfg.Catalog, title: "•••"}
	})
	rec := s.request(http.MethodPost, "/mcp/oauth/prepare", catalogTarget, s.sessionCookie())
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Server name must contain a letter or digit") {
		t.Fatalf("prepare with a letterless title = %d %s, want the 400 name message", rec.Code, rec.Body.String())
	}
	if n := s.attemptCount(); n != 0 {
		t.Fatalf("a refused name left %d attempts", n)
	}
}

// The dialog's draft signs in with its own fields: the row takes the
// submitted name, endpoint, headers and timeout, the grant is sealed
// beside them, and the live connection dispatches under the draft.
func TestOAuthConnectInstallsTheDraft(t *testing.T) {
	s := newOAuthStack(t, nil)
	yes := true
	timeout := int64(7500)
	p := s.prepare(draftPrepareBody(t, apitypes.CreateMcpServerRequest{
		Name: "Draft Helper", CatalogName: "io.github.x/remote", URL: s.mcp.URL,
		Headers:             map[string]string{"X-Api-Key": "draft-secret"},
		TimeoutMs:           &timeout,
		AllowPrivateNetwork: &yes, AllowPlaintext: &yes,
	}))
	id := s.connect(p)
	row := s.row(id)
	keys, err := mcpserver.DecodeStrings(row.HeaderKeys)
	if err != nil {
		t.Fatalf("decode header keys: %v", err)
	}
	if row.Name != "Draft Helper" || row.ToolPrefix != "Draft_Helper" ||
		row.Url.String != s.mcp.URL || row.AuthMode != mcp.AuthModeOAuth ||
		!row.TimeoutMs.Valid || row.TimeoutMs.Int64 != 7500 ||
		row.AllowPrivateNetwork != 1 || row.AllowPlaintext != 1 ||
		!equalStrings(keys, []string{"X-Api-Key"}) ||
		row.CatalogName.String != "io.github.x/remote" || row.CatalogTitle.String != "Fixture Remote" {
		t.Fatalf("draft row = %+v", row)
	}
	for _, reason := range []string{"destination_approved", "plaintext_approved"} {
		if got := auditCount(t, s.sqlDB, id, reason); got != 1 {
			t.Fatalf("draft %s audit rows = %d, want 1", reason, got)
		}
	}
	if got := unsealedHeaders(t, s.sqlDB, id); got["X-Api-Key"] != "draft-secret" {
		t.Fatalf("sealed headers = %v", got)
	}
	if _, err := s.grants.Load(s.ctx, id); err != nil {
		t.Fatalf("sealed grant: %v", err)
	}
	tool, err := s.queries.GetTool(s.ctx, mcp.CatalogID(id, "echo"))
	if err != nil {
		t.Fatalf("published tool: %v", err)
	}
	if tool.Enabled != 1 || mcp.ToolName(row.ToolPrefix, "echo") != "Draft_Helper__echo" {
		t.Fatalf("draft tool = enabled %d name %q", tool.Enabled, mcp.ToolName(row.ToolPrefix, "echo"))
	}
	client, ok := s.manager.Get(id)
	if !ok {
		t.Fatal("the verified draft connection is not live")
	}
	live, ok := client.InvokableByRemote("echo")
	if !ok {
		t.Fatal("echo not live on the draft connection")
	}
	out, err := live.InvokableRun(s.ctx, `{"text":"draft round"}`)
	if err != nil || out != "draft round" {
		t.Fatalf("draft tool call = %q, %v", out, err)
	}
}

// A blank Authorization line behaves like the prefill's blank field: it
// is dropped before the target is sealed, so the committed connection
// carries only the other static headers beside the managed grant.
func TestOAuthConnectDraftDropsBlankAuthorization(t *testing.T) {
	s := newOAuthStack(t, nil)
	yes := true
	p := s.prepare(draftPrepareBody(t, apitypes.CreateMcpServerRequest{
		Name: "Draft Helper", URL: s.mcp.URL,
		Headers:             map[string]string{"Authorization": "", "X-Keep": "kept"},
		AllowPrivateNetwork: &yes, AllowPlaintext: &yes,
	}))
	id := s.connect(p)
	row := s.row(id)
	keys, err := mcpserver.DecodeStrings(row.HeaderKeys)
	if err != nil {
		t.Fatalf("decode header keys: %v", err)
	}
	if !equalStrings(keys, []string{"X-Keep"}) {
		t.Fatalf("header keys = %v, want only X-Keep", keys)
	}
	headers := unsealedHeaders(t, s.sqlDB, id)
	if len(headers) != 1 || headers["X-Keep"] != "kept" {
		t.Fatalf("sealed headers = %v, want X-Keep alone", headers)
	}
	if _, ok := headers["Authorization"]; ok {
		t.Fatalf("sealed headers kept Authorization: %v", headers)
	}
}

// A prefix taken between prepare and the callback is a conflict at
// commit: one 409-equivalent return, no second row.
func TestOAuthDraftCommitRejectsAPrefixRace(t *testing.T) {
	s := newOAuthStack(t, nil)
	yes := true
	p := s.prepare(draftPrepareBody(t, apitypes.CreateMcpServerRequest{
		Name: "Draft Helper", URL: s.mcp.URL,
		AllowPrivateNetwork: &yes, AllowPlaintext: &yes,
	}))
	testdb.SeedMcpServer(t, s.sqlDB, "Draft Helper", s.mcp.URL)
	loc := s.redirect(s.consented(p, false))
	if got := loc.Query().Get("oauth_error"); got != mcpauth.ReasonConflict {
		t.Fatalf("race outcome = %q, want %q", got, mcpauth.ReasonConflict)
	}
	if s.serverCount() != 1 {
		t.Fatalf("servers after the refused draft = %d, want the seeded row alone", s.serverCount())
	}
}

// An entry with no title installs under its registry name.
func TestOAuthConnectFallsBackToTheRegistryName(t *testing.T) {
	s := newOAuthStack(t, func(cfg *mcpauth.Config) {
		cfg.Catalog = titledCatalog{inner: cfg.Catalog}
	})
	row := s.row(s.connect(s.prepare(catalogTarget)))
	if row.Name != "io.github.x/remote" || row.ToolPrefix != "io_github_x_remote" {
		t.Fatalf("installed row = %q/%q, want the registry name", row.Name, row.ToolPrefix)
	}
}

// Two returns of one attempt race for the claim: exactly one completes.
func TestOAuthConcurrentCallbacksInstallOnce(t *testing.T) {
	s := newOAuthStack(t, nil)
	p := s.prepare(catalogTarget)
	target, err := url.Parse(s.as.Consent(t, p.AuthorizeURL))
	if err != nil {
		t.Fatal(err)
	}
	target.Path = strings.TrimPrefix(target.Path, "/api")
	var wg sync.WaitGroup
	recs := make([]*httptest.ResponseRecorder, 2)
	for i := range recs {
		wg.Go(func() { recs[i] = s.request(http.MethodGet, target.RequestURI(), "", p.binding) })
	}
	wg.Wait()
	installed, refused := 0, 0
	for _, rec := range recs {
		switch rec.Code {
		case http.StatusSeeOther:
			installed++
			loc, err := url.Parse(rec.Header().Get("Location"))
			if err != nil || loc.Query().Get("oauth") != "connected" {
				t.Fatalf("winner returned %q", rec.Header().Get("Location"))
			}
		case http.StatusBadRequest:
			refused++
		default:
			t.Fatalf("concurrent callback = %d %q", rec.Code, rec.Body.String())
		}
	}
	if installed != 1 || refused != 1 || s.serverCount() != 1 {
		t.Fatalf("concurrent callbacks: installed=%d refused=%d servers=%d", installed, refused, s.serverCount())
	}
}

// An explicit authMode=manual PATCH verifies with static credentials and
// removes the managed grant in the same commit.
func TestOAuthExplicitManualCutover(t *testing.T) {
	s := newOAuthStack(t, nil)
	id := s.connect(s.prepare(catalogTarget))
	if rec := s.request(http.MethodPatch, "/mcp/servers/"+id, `{"authMode":"oauth"}`, s.sessionCookie()); rec.Code != http.StatusBadRequest {
		t.Fatalf("authMode=oauth = %d, want 400", rec.Code)
	}
	tokens := s.as.AccessTokens()
	static := "Bearer " + tokens[len(tokens)-1]
	body := `{"authMode":"manual","headers":{"Authorization":"` + static + `"}}`
	if rec := s.request(http.MethodPatch, "/mcp/servers/"+id, body, s.sessionCookie()); rec.Code != http.StatusOK {
		t.Fatalf("manual cutover = %d %s", rec.Code, rec.Body.String())
	}
	row := s.row(id)
	if row.AuthMode != mcp.AuthModeManual || row.OauthGeneration != "" {
		t.Fatalf("row after the cutover = %+v; want manual with no generation", row)
	}
	if _, err := s.grants.Load(s.ctx, id); err == nil {
		t.Fatal("the manual cutover kept the managed grant")
	}
	cfg, err := mcpserver.Config(s.ctx, row, s.vault, s.grants)
	if err != nil || cfg.Headers["Authorization"] != static {
		t.Fatalf("static credentials after the cutover = %v, %v", cfg.Headers, err)
	}
	if _, live := s.manager.Get(id); !live {
		t.Fatal("the cutover did not republish the verified client")
	}
}

// A manual cutover bundled with a rename onto a taken name is the
// name's conflict, like any other edit: the cutover, the rename and the
// grant removal are one commit, so none of them lands.
func TestOAuthManualCutoverRejectsTakenName(t *testing.T) {
	s := newOAuthStack(t, nil)
	id := s.connect(s.prepare(catalogTarget))
	before := s.row(id)
	testdb.SeedMcpServer(t, s.sqlDB, "taken", s.mcp.URL, func(p *db.CreateMcpServerParams) {
		p.Name = "Taken Name"
	})
	tokens := s.as.AccessTokens()
	static := "Bearer " + tokens[len(tokens)-1]
	body := `{"authMode":"manual","name":"Taken Name","headers":{"Authorization":"` + static + `"}}`
	rec := s.request(http.MethodPatch, "/mcp/servers/"+id, body, s.sessionCookie())
	if rec.Code != http.StatusConflict {
		t.Fatalf("cutover onto a taken name = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if want := `{"message":"Another server already uses the tool prefix \"Taken_Name\". Change the name."}`; strings.TrimSpace(rec.Body.String()) != want {
		t.Errorf("body = %s, want %s", rec.Body.String(), want)
	}
	if after := s.row(id); after.Name != before.Name || after.AuthMode != before.AuthMode ||
		after.OauthGeneration != before.OauthGeneration {
		t.Errorf("row after the rejected cutover: name %q, auth %q/%q; want it unchanged",
			after.Name, after.AuthMode, after.OauthGeneration)
	}
	if _, err := s.grants.Load(s.ctx, id); err != nil {
		t.Fatalf("the rejected cutover touched the grant: %v", err)
	}
}

// A provider that fails the exchange leaves no server, no grant, and no
// reuseable attempt behind.
func TestOAuthExchangeFailureLeavesNothingBehind(t *testing.T) {
	s := newOAuthStack(t, func(cfg *mcpauth.Config) {
		base := cfg.Client
		cfg.Client = func(destination string, allowPrivate bool) (*http.Client, error) {
			if strings.HasSuffix(destination, "/token") {
				return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, errors.New("provider down")
				})}, nil
			}
			return base(destination, allowPrivate)
		}
	})
	p := s.prepare(catalogTarget)
	loc := s.redirect(s.consented(p, false))
	if got := loc.Query().Get("oauth_error"); got != mcpauth.ReasonExchangeFailed {
		t.Fatalf("exchange failure outcome = %q, want %q", got, mcpauth.ReasonExchangeFailed)
	}
	if s.serverCount() != 0 {
		t.Fatal("a failed exchange installed a server")
	}
	if _, err := s.queries.GetMcpOAuthAttempt(s.ctx, p.AttemptID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("the failed callback left its claimed attempt: %v", err)
	}
}

// A connection check the protected server refuses leaves nothing
// installed.
func TestOAuthVerificationRejectionLeavesNothingBehind(t *testing.T) {
	oauthMCPValidator = func(string) bool { return false }
	t.Cleanup(func() { oauthMCPValidator = nil })
	s := newOAuthStack(t, nil)
	p := s.prepare(catalogTarget)
	loc := s.redirect(s.consented(p, false))
	if got := loc.Query().Get("oauth_error"); got != mcpauth.ReasonVerifyFailed {
		t.Fatalf("verification rejection outcome = %q, want %q", got, mcpauth.ReasonVerifyFailed)
	}
	if s.serverCount() != 0 {
		t.Fatal("a rejected verification installed a server")
	}
	if _, err := s.queries.GetMcpOAuthAttempt(s.ctx, p.AttemptID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("the rejected callback left its claimed attempt: %v", err)
	}
}

// The row read at prepare is re-checked inside the commit transaction:
// a withdrawn approval (or a toggled server) during the ten-second
// verification window fails the commit for disabled rows too, where no
// publication fence follows.
func TestOAuthCommitFencesARowChangeDuringVerification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate string
	}{
		{"withdrawn private approval", `UPDATE mcp_servers SET allow_private_network = 0 WHERE id = ?`},
		{"withdrawn plaintext approval", `UPDATE mcp_servers SET allow_plaintext = 0 WHERE id = ?`},
		{"server switched on", `UPDATE mcp_servers SET enabled = 1 WHERE id = ?`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				s        *oauthStack
				helperID string
			)
			oauthMCPValidator = func(token string) bool {
				if _, err := s.sqlDB.Exec(tc.mutate, helperID); err != nil {
					t.Errorf("mutate the row: %v", err)
				}
				return s.as.IsValidAccessToken(token)
			}
			t.Cleanup(func() { oauthMCPValidator = nil })
			s = newOAuthStack(t, nil)
			helperID = s.seedServer("Helper", s.mcp.URL)
			if _, err := s.sqlDB.Exec(`UPDATE mcp_servers SET enabled = 0 WHERE id = ?`, helperID); err != nil {
				t.Fatal(err)
			}

			loc := s.redirect(s.consented(s.prepare(serverTarget(helperID)), false))
			if got := loc.Query().Get("oauth_error"); got != mcpauth.ReasonTargetChanged {
				t.Fatalf("row change outcome = %q, want %q", got, mcpauth.ReasonTargetChanged)
			}
			if _, err := s.grants.Load(s.ctx, helperID); !errors.Is(err, mcpauth.ErrNoGrant) {
				t.Fatalf("a refused commit sealed a grant: %v", err)
			}
			if row := s.row(helperID); row.AuthMode != mcp.AuthModeManual || row.OauthGeneration != "" {
				t.Fatalf("row after the refused commit = %+v", row)
			}
		})
	}
}

// The private-destination approval an installed server received covers
// every protocol request of its sign-in — metadata, registration, the
// exchange and a later refresh — and the sealed grant carries it.
// Without the approval the flow refuses before any provider contact.
func TestOAuthProtocolClientFollowsTheServerApproval(t *testing.T) {
	t.Run("approved server", func(t *testing.T) {
		var mu sync.Mutex
		flags := map[string]bool{}
		var as *oauthtest.Server
		record := func(destination string, allowPrivate bool) (*http.Client, error) {
			mu.Lock()
			flags[destination] = allowPrivate
			mu.Unlock()
			return as.Client(), nil
		}
		s := newOAuthStack(t, func(c *mcpauth.Config) { c.Client = record }, oauthtest.WithTokenLifetime(time.Hour))
		as = s.as
		oauthStackGrantClient = record
		t.Cleanup(func() { oauthStackGrantClient = nil })

		// taken drains what the flow asked for, so each leg is read alone.
		taken := func() map[string]bool {
			mu.Lock()
			defer mu.Unlock()
			seen := maps.Clone(flags)
			clear(flags)
			return seen
		}

		helperID := s.seedServer("Helper", s.mcp.URL)
		p := s.prepare(serverTarget(helperID))
		if loc := s.redirect(s.consented(p, false)); loc.Query().Get("oauth") != "connected" {
			t.Fatalf("approved sign-in return = %s", loc)
		}
		seen := taken()
		for _, destination := range []string{as.URL, as.URL + "/register", as.URL + "/token"} {
			if allow, ok := seen[destination]; !ok || !allow {
				t.Fatalf("sign-in requests = %v; want the approved flag on %q", seen, destination)
			}
		}
		if cred, err := s.grants.Load(s.ctx, helperID); err != nil || !cred.AllowPrivateNetwork {
			t.Fatalf("sealed grant approval = %+v, %v; want it carried", cred, err)
		}

		// The refresh the same grant serves keeps the policy.
		s.clock.Advance(time.Hour)
		client, live := s.manager.Get(helperID)
		if !live {
			t.Fatal("no live client")
		}
		inv, ok := client.InvokableByRemote("echo")
		if !ok {
			t.Fatal("echo tool not live")
		}
		if _, err := inv.InvokableRun(s.ctx, `{"text":"after refresh"}`); err != nil {
			t.Fatalf("call after expiry: %v", err)
		}
		if s.as.RefreshCount() != 1 {
			t.Fatalf("refreshes = %d; want one", s.as.RefreshCount())
		}
		refreshed := taken()
		if allow, ok := refreshed[as.URL+"/token"]; !ok || !allow {
			t.Fatalf("refresh requests = %v; want the approved flag on the token endpoint", refreshed)
		}
		if cred, err := s.grants.Load(s.ctx, helperID); err != nil || !cred.AllowPrivateNetwork {
			t.Fatalf("rotated grant approval = %+v, %v; want it carried", cred, err)
		}

		// Revoking the approval after the sign-in ends the approved
		// source: the next resolve rebuilds it, refresh dials without
		// the approval, and the rotation seals the withdrawal.
		before, _, err := s.grants.Resolve(s.ctx, s.row(helperID))
		if err != nil {
			t.Fatalf("resolve before revocation: %v", err)
		}
		taken()
		if rec := s.request(http.MethodPatch, "/mcp/servers/"+helperID,
			`{"allowPrivateNetwork":false}`, s.sessionCookie()); rec.Code != http.StatusOK {
			t.Fatalf("revoking edit = %d %s", rec.Code, rec.Body.String())
		}
		after, _, err := s.grants.Resolve(s.ctx, s.row(helperID))
		if err != nil {
			t.Fatalf("resolve after revocation: %v", err)
		}
		if before == after {
			t.Fatal("revocation kept the approved source serving")
		}
		s.clock.Advance(time.Hour)
		if _, err := after.Token(s.ctx); err != nil {
			t.Fatalf("refresh after revocation: %v", err)
		}
		revoked := taken()
		if allow, ok := revoked[as.URL+"/token"]; !ok || allow {
			t.Fatalf("refresh requests = %v; want the public-only flag on the token endpoint", revoked)
		}
		if cred, err := s.grants.Load(s.ctx, helperID); err != nil || cred.AllowPrivateNetwork {
			t.Fatalf("revoked grant approval = %+v, %v; want the withdrawal sealed", cred, err)
		}
	})

	t.Run("client-ID metadata document", func(t *testing.T) {
		docURL := ""
		doc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"client_id":"` + docURL + `","client_name":"ava","redirect_uris":["` + oauthOrigin + `/api/mcp/oauth/callback"],"token_endpoint_auth_method":"none"}`))
		}))
		defer doc.Close()
		docURL = doc.URL + "/client.json"

		var mu sync.Mutex
		flags := map[string]bool{}
		var as *oauthtest.Server
		record := func(destination string, allowPrivate bool) (*http.Client, error) {
			mu.Lock()
			flags[destination] = allowPrivate
			mu.Unlock()
			if destination == docURL {
				return doc.Client(), nil
			}
			return as.Client(), nil
		}
		metadataURLs := map[string]string{}
		s := newOAuthStack(t, func(c *mcpauth.Config) {
			c.MetadataURLs = metadataURLs
			c.Client = record
		}, oauthtest.WithClientIDMetadataDocument(docURL, oauthOrigin+"/api/mcp/oauth/callback"))
		as = s.as
		metadataURLs[as.URL] = docURL

		helperID := s.seedServer("Helper", s.mcp.URL)
		s.prepare(serverTarget(helperID))
		mu.Lock()
		defer mu.Unlock()
		if allow, ok := flags[docURL]; !ok || !allow {
			t.Fatalf("client-ID document requests = %v; want the approved flag on %q", flags, docURL)
		}
	})

	t.Run("unapproved server", func(t *testing.T) {
		var mu sync.Mutex
		requested := map[string]bool{}
		var as *oauthtest.Server
		s := newOAuthStack(t, func(c *mcpauth.Config) {
			c.Client = func(destination string, allowPrivate bool) (*http.Client, error) {
				mu.Lock()
				requested[destination] = allowPrivate
				mu.Unlock()
				return as.Client(), nil
			}
		})
		as = s.as
		plainID := testdb.SeedMcpServer(t, s.sqlDB, "plain", s.mcp.URL, func(p *db.CreateMcpServerParams) {
			p.AllowPrivateNetwork = 0
		})
		rec := s.request(http.MethodPost, "/mcp/oauth/prepare", serverTarget(plainID), s.sessionCookie())
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("prepare = %d %s; want the public-only refusal", rec.Code, rec.Body.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requested) != 0 {
			t.Fatalf("an unapproved server contacted the provider: %v", requested)
		}
	})

	t.Run("catalog target", func(t *testing.T) {
		var mu sync.Mutex
		requested := map[string]bool{}
		var as *oauthtest.Server
		s := newOAuthStack(t, func(c *mcpauth.Config) {
			c.NewInstallPolicy = nil
			c.Client = func(destination string, allowPrivate bool) (*http.Client, error) {
				mu.Lock()
				requested[destination] = allowPrivate
				mu.Unlock()
				return as.Client(), nil
			}
		})
		as = s.as
		rec := s.request(http.MethodPost, "/mcp/oauth/prepare", catalogTarget, s.sessionCookie())
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("prepare = %d %s; want the missing-approval refusal", rec.Code, rec.Body.String())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(requested) != 0 {
			t.Fatalf("a catalog target contacted the provider: %v", requested)
		}
	})
}

// Withdrawing the destination approval while an attempt is pending
// fails the commit instead of sealing private access.
func TestOAuthWithdrawnApprovalFailsTheCommit(t *testing.T) {
	s := newOAuthStack(t, nil)
	helperID := s.seedServer("Helper", s.mcp.URL)
	p := s.prepare(serverTarget(helperID))
	if _, err := s.sqlDB.Exec(`UPDATE mcp_servers SET allow_private_network = 0 WHERE id = ?`, helperID); err != nil {
		t.Fatal(err)
	}
	loc := s.redirect(s.consented(p, false))
	if got := loc.Query().Get("oauth_error"); got != mcpauth.ReasonTargetChanged {
		t.Fatalf("withdrawn approval return = %q, want %q", got, mcpauth.ReasonTargetChanged)
	}
	if s.serverCount() != 1 {
		t.Fatalf("servers after the failed commit = %d; want the original row only", s.serverCount())
	}
	if _, err := s.grants.Load(s.ctx, helperID); !errors.Is(err, mcpauth.ErrNoGrant) {
		t.Fatalf("grant after the failed commit: %v", err)
	}
}
