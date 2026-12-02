// Package oauthtest serves an in-process HTTPS OAuth authorization
// server for tests: RFC 8414/OIDC discovery, RFC 7591 dynamic
// registration, a consent redirect acting as the user agent, and
// code+PKCE token endpoints with refresh rotation. It is a normal
// package (not a _test.go) so every test package — mcpauth, API and
// transport tests — drives the same fixture.
package oauthtest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// Request records one /authorize, /token, or /register request. Fields
// that do not apply to the endpoint stay zero.
type Request struct {
	Path            string
	GrantType       string
	ClientID        string
	Resource        string
	Scope           string
	ErrorCode       string
	HasCodeVerifier bool
	HasClientSecret bool
	ApplicationType string
}

// RegisteredClient is one client the fixture accepts: registered
// dynamically, configured statically, or adopted from a client-ID
// metadata document. An empty RedirectURIs slice accepts any redirect
// URI (the static-client convenience).
type RegisteredClient struct {
	ID                      string
	Secret                  string
	ApplicationType         string
	TokenEndpointAuthMethod string
	RedirectURIs            []string
}

// Server is one running authorization-server fixture.
type Server struct {
	// URL is the issuer base, an https://127.0.0.1:PORT address with
	// the configured issuer path appended.
	URL string

	srv       *httptest.Server
	cfg       config
	mu        sync.Mutex
	clients   []RegisteredClient
	codes     map[string]pendingCode
	tokens    map[string]time.Time
	access    []string
	refresh   map[string]string
	requests  []Request
	refreshes int
}

// pendingCode is one authorization code awaiting exchange.
type pendingCode struct {
	clientID  string
	redirect  string
	challenge string
	resource  string
}

// config is the fixture's behavior; zero values keep defaults.
type config struct {
	staticID       string
	staticSecret   string
	noRegistration bool
	issuerPath     string
	oidcOnly       bool
	variant        func(doc map[string]any)
	lifetime       time.Duration
	rotate         bool
	docURL         string
	docRedirects   []string
	issuedMethod   string
	refuseRegister bool
}

// Option customizes the fixture.
type Option func(*config)

// WithStaticClient pre-registers one client with an ID and secret,
// for advanced (supplied credential) setup. It accepts any redirect URI.
func WithStaticClient(id, secret string) Option {
	return func(c *config) { c.staticID, c.staticSecret = id, secret }
}

// WithoutRegistration removes the registration endpoint and route.
func WithoutRegistration() Option {
	return func(c *config) { c.noRegistration = true }
}

// WithIssuerPath places the issuer under a path (for example "/tenant"),
// exercising the path-inserted metadata locations.
func WithIssuerPath(path string) Option {
	return func(c *config) { c.issuerPath = path }
}

// WithOIDCDiscoveryOnly serves only the OpenID Connect discovery
// locations, exercising the RFC 8414 → OIDC candidate fallback.
func WithOIDCDiscoveryOnly() Option {
	return func(c *config) { c.oidcOnly = true }
}

// WithMetadataVariant mutates the metadata document before it is
// served, for validation and preference tests.
func WithMetadataVariant(variant func(doc map[string]any)) Option {
	return func(c *config) { c.variant = variant }
}

// WithTokenLifetime sets how long issued access tokens live and the
// expires_in value the token endpoint reports.
func WithTokenLifetime(d time.Duration) Option {
	return func(c *config) { c.lifetime = d }
}

// WithRefreshRotation controls whether a refresh grant returns a new
// refresh token (the default) or retains the presented one.
func WithRefreshRotation(on bool) Option {
	return func(c *config) { c.rotate = on }
}

// WithClientIDMetadataDocument adopts the client whose client-ID
// metadata document lives at documentURL (served by whoever hosts that
// URL) with the given redirect URIs.
func WithClientIDMetadataDocument(documentURL string, redirectURIs ...string) Option {
	return func(c *config) { c.docURL, c.docRedirects = documentURL, redirectURIs }
}

// WithIssuedAuthMethod makes the registration endpoint issue that
// token-endpoint auth method whatever the request asked for, the way
// GitLab answers a secret-method request with a public PKCE client.
// The advertised metadata is unchanged; combine with
// WithMetadataVariant to drop "none" from the advertised list.
func WithIssuedAuthMethod(method string) Option {
	return func(c *config) { c.issuedMethod = method }
}

// WithRegistrationRefused makes /register answer 403 the way Figma
// refuses every dynamic registration: the endpoint is advertised, but
// no client ava registers is accepted.
func WithRegistrationRefused() Option {
	return func(c *config) { c.refuseRegister = true }
}

// Start runs the fixture until the test ends.
func Start(tb testing.TB, opts ...Option) *Server {
	tb.Helper()
	cfg := config{lifetime: time.Hour, rotate: true}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.issuerPath != "" {
		if !strings.HasPrefix(cfg.issuerPath, "/") {
			cfg.issuerPath = "/" + cfg.issuerPath
		}
		cfg.issuerPath = strings.TrimSuffix(cfg.issuerPath, "/")
	}
	s := &Server{
		cfg:     cfg,
		codes:   make(map[string]pendingCode),
		tokens:  make(map[string]time.Time),
		refresh: make(map[string]string),
	}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	tb.Cleanup(s.srv.Close)
	s.URL = s.srv.URL + cfg.issuerPath
	if cfg.staticID != "" {
		method := "none"
		if cfg.staticSecret != "" {
			method = "client_secret_basic"
		}
		s.clients = append(s.clients, RegisteredClient{
			ID:                      cfg.staticID,
			Secret:                  cfg.staticSecret,
			ApplicationType:         "web",
			TokenEndpointAuthMethod: method,
		})
	}
	if cfg.docURL != "" {
		s.clients = append(s.clients, RegisteredClient{
			ID:                      cfg.docURL,
			ApplicationType:         "web",
			TokenEndpointAuthMethod: "none",
			RedirectURIs:            cfg.docRedirects,
		})
	}
	return s
}

// Client returns an HTTP client that trusts the fixture certificate,
// uses no proxy, and does not follow redirects.
func (s *Server) Client() *http.Client {
	transport := s.srv.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 10 * time.Second,
	}
}

// Consent acts as the consenting user agent for authorizeURL: it
// validates the request (response_type=code, a known client, a
// registered redirect URI, a nonempty state, and an S256 code
// challenge), then returns the 302 Location the authorization endpoint
// issued — the callback URL carrying code, state, and iss — without
// following it.
func (s *Server) Consent(tb testing.TB, authorizeURL string) string {
	tb.Helper()
	return s.getAuthorize(tb, s.validateAuthorize(tb, authorizeURL), false)
}

// Deny acts as the refusing user agent: it returns the 302 Location
// carrying error=access_denied (plus state and iss) without following
// it.
func (s *Server) Deny(tb testing.TB, authorizeURL string) string {
	tb.Helper()
	return s.getAuthorize(tb, s.validateAuthorize(tb, authorizeURL), true)
}

// IsValidAccessToken reports whether token was issued by the fixture
// and has not expired.
func (s *Server) IsValidAccessToken(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	expiry, ok := s.tokens[token]
	return ok && time.Now().Before(expiry)
}

// Requests returns every /authorize, /token, and /register request in
// order.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// AccessTokens returns every issued access token, oldest first.
func (s *Server) AccessTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.access...)
}

// RefreshCount returns how many refresh-token grants the fixture
// served.
func (s *Server) RefreshCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refreshes
}

// Clients returns every registered or adopted client.
func (s *Server) Clients() []RegisteredClient {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]RegisteredClient(nil), s.clients...)
}

// validateAuthorize performs the user-agent-side checks before the
// consent request is sent.
func (s *Server) validateAuthorize(tb testing.TB, authorizeURL string) *url.URL {
	tb.Helper()
	u, err := url.Parse(authorizeURL)
	if err != nil {
		tb.Fatalf("authorize URL %q: %v", authorizeURL, err)
	}
	q := u.Query()
	if q.Get("response_type") != "code" {
		tb.Fatalf("response_type = %q, want code", q.Get("response_type"))
	}
	client, ok := s.lookupClient(q.Get("client_id"))
	if !ok {
		tb.Fatalf("unknown client_id %q", q.Get("client_id"))
	}
	if !s.clientAllowsRedirect(client, q.Get("redirect_uri")) {
		tb.Fatalf("redirect_uri %q not registered for %q", q.Get("redirect_uri"), client.ID)
	}
	if q.Get("state") == "" {
		tb.Fatal("state empty")
	}
	if q.Get("code_challenge") == "" {
		tb.Fatal("code_challenge missing")
	}
	if q.Get("code_challenge_method") != "S256" {
		tb.Fatalf("code_challenge_method = %q, want S256", q.Get("code_challenge_method"))
	}
	return u
}

// getAuthorize performs the consent or denial GET and returns the 302
// Location.
func (s *Server) getAuthorize(tb testing.TB, u *url.URL, deny bool) string {
	tb.Helper()
	req, err := http.NewRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		tb.Fatalf("authorize request: %v", err)
	}
	if deny {
		req.Header.Set("X-Oauthtest-Deny", "1")
	}
	resp, err := s.Client().Do(req)
	if err != nil {
		tb.Fatalf("authorize request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusFound {
		tb.Fatalf("authorize status = %d, want 302", resp.StatusCode)
	}
	location := resp.Header.Get("Location")
	if location == "" {
		tb.Fatal("authorize response has no Location")
	}
	return location
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	switch p := r.URL.Path; {
	case !s.cfg.oidcOnly && p == "/.well-known/oauth-authorization-server"+s.cfg.issuerPath:
		s.serveMetadata(w)
	case p == "/.well-known/openid-configuration"+s.cfg.issuerPath,
		p == s.cfg.issuerPath+"/.well-known/openid-configuration":
		s.serveMetadata(w)
	case !s.cfg.noRegistration && p == s.cfg.issuerPath+"/register":
		s.serveRegister(w, r)
	case p == s.cfg.issuerPath+"/authorize":
		s.serveAuthorize(w, r)
	case p == s.cfg.issuerPath+"/token":
		s.serveToken(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) serveMetadata(w http.ResponseWriter) {
	doc := map[string]any{
		"issuer":                                         s.URL,
		"authorization_endpoint":                         s.URL + "/authorize",
		"token_endpoint":                                 s.URL + "/token",
		"code_challenge_methods_supported":               []any{"S256"},
		"token_endpoint_auth_methods_supported":          []any{"none", "client_secret_basic", "client_secret_post"},
		"scopes_supported":                               []any{"openid", "profile", "mcp:tools"},
		"authorization_response_iss_parameter_supported": true,
		"client_id_metadata_document_supported":          true,
	}
	if !s.cfg.noRegistration {
		doc["registration_endpoint"] = s.URL + "/register"
	}
	if s.cfg.variant != nil {
		s.cfg.variant(doc)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

func (s *Server) serveRegister(w http.ResponseWriter, r *http.Request) {
	if s.cfg.refuseRegister {
		s.record(Request{Path: s.cfg.issuerPath + "/register", ErrorCode: "registration_refused"})
		writeError(w, http.StatusForbidden, "registration_refused")
		return
	}
	var req struct {
		RedirectURIs            []string `json:"redirect_uris"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		ClientName              string   `json:"client_name"`
		ApplicationType         string   `json:"application_type"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&req); err != nil {
		s.record(Request{Path: s.cfg.issuerPath + "/register", ErrorCode: "invalid_client_metadata"})
		writeError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	s.record(Request{Path: s.cfg.issuerPath + "/register", ApplicationType: req.ApplicationType})
	if len(req.RedirectURIs) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_redirect_uri")
		return
	}
	switch req.TokenEndpointAuthMethod {
	case "none", "client_secret_basic", "client_secret_post":
	default:
		writeError(w, http.StatusBadRequest, "invalid_client_metadata")
		return
	}
	// The server decides the client's type: with WithIssuedAuthMethod it
	// answers a secret-method request with a public PKCE client, as
	// GitLab does.
	issued := req.TokenEndpointAuthMethod
	if s.cfg.issuedMethod != "" {
		issued = s.cfg.issuedMethod
	}
	client := RegisteredClient{
		ID:                      "client-" + randomHex(),
		ApplicationType:         req.ApplicationType,
		TokenEndpointAuthMethod: issued,
		RedirectURIs:            req.RedirectURIs,
	}
	if issued != "none" {
		client.Secret = "secret-" + randomHex()
	}
	s.mu.Lock()
	s.clients = append(s.clients, client)
	s.mu.Unlock()
	resp := map[string]any{
		"client_id":                  client.ID,
		"client_id_issued_at":        time.Now().Unix(),
		"client_name":                req.ClientName,
		"redirect_uris":              req.RedirectURIs,
		"grant_types":                req.GrantTypes,
		"response_types":             req.ResponseTypes,
		"application_type":           req.ApplicationType,
		"token_endpoint_auth_method": issued,
	}
	if client.Secret != "" {
		resp["client_secret"] = client.Secret
	}
	if issued == "none" {
		resp["require_pkce"] = true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) serveAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	clientID := q.Get("client_id")
	redirectURI := q.Get("redirect_uri")
	state := q.Get("state")
	s.record(Request{
		Path:            s.cfg.issuerPath + "/authorize",
		ClientID:        clientID,
		Resource:        q.Get("resource"),
		Scope:           q.Get("scope"),
		HasCodeVerifier: q.Get("code_challenge") != "",
	})
	client, ok := s.lookupClient(clientID)
	if !ok || q.Get("response_type") != "code" || !s.clientAllowsRedirect(client, redirectURI) || state == "" ||
		q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	params := url.Values{}
	params.Set("state", state)
	params.Set("iss", s.URL)
	if r.Header.Get("X-Oauthtest-Deny") == "1" {
		params.Set("error", "access_denied")
	} else {
		code := "ac_" + randomHex()
		s.mu.Lock()
		s.codes[code] = pendingCode{
			clientID: clientID, redirect: redirectURI,
			challenge: q.Get("code_challenge"), resource: q.Get("resource"),
		}
		s.mu.Unlock()
		params.Set("code", code)
	}
	u, err := url.Parse(redirectURI)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	query := u.Query()
	for key, values := range params {
		for _, value := range values {
			query.Set(key, value)
		}
	}
	u.RawQuery = query.Encode()
	w.Header().Set("Location", u.String())
	w.WriteHeader(http.StatusFound)
}

func (s *Server) serveToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	form := r.PostForm
	clientID, secret, viaBasic := clientCredentials(r, form)
	req := Request{
		Path:            s.cfg.issuerPath + "/token",
		GrantType:       form.Get("grant_type"),
		ClientID:        clientID,
		Resource:        form.Get("resource"),
		Scope:           form.Get("scope"),
		HasCodeVerifier: form.Get("code_verifier") != "",
		HasClientSecret: secret != "",
	}
	fail := func(code string) {
		req.ErrorCode = code
		s.record(req)
		writeError(w, http.StatusBadRequest, code)
	}
	client, ok := s.lookupClient(clientID)
	if !ok {
		fail("invalid_client")
		return
	}
	// One client authentication method per request (RFC 6749 §2.3):
	// the method the client registered decides where its identity rides.
	if viaBasic && (form.Has("client_id") || form.Has("client_secret")) {
		fail("invalid_request")
		return
	}
	switch client.TokenEndpointAuthMethod {
	case "none":
		if viaBasic || secret != "" {
			fail("invalid_client")
			return
		}
	case "client_secret_basic":
		if !viaBasic {
			fail("invalid_client")
			return
		}
	case "client_secret_post":
		if viaBasic {
			fail("invalid_client")
			return
		}
	}
	if client.Secret != "" && !secretMatches(client.Secret, secret, viaBasic) {
		fail("invalid_client")
		return
	}
	switch req.GrantType {
	case "authorization_code":
		code, exists := s.popCode(form.Get("code"))
		if !exists || code.clientID != client.ID ||
			form.Get("redirect_uri") != code.redirect ||
			(code.resource != "" && form.Get("resource") != code.resource) ||
			form.Get("code_verifier") == "" ||
			s256Challenge(form.Get("code_verifier")) != code.challenge {
			fail("invalid_grant")
			return
		}
	case "refresh_token":
		presented := form.Get("refresh_token")
		s.mu.Lock()
		owner, valid := s.refresh[presented]
		if !valid || owner != client.ID {
			s.mu.Unlock()
			fail("invalid_grant")
			return
		}
		if s.cfg.rotate {
			delete(s.refresh, presented)
		}
		s.refreshes++
		s.mu.Unlock()
	default:
		fail("unsupported_grant_type")
		return
	}
	s.record(req)
	access := "at_" + randomHex()
	refresh := "rt_" + randomHex()
	now := time.Now()
	s.mu.Lock()
	s.tokens[access] = now.Add(s.cfg.lifetime)
	s.access = append(s.access, access)
	s.mu.Unlock()
	grant := map[string]any{
		"access_token": access,
		"token_type":   "Bearer",
		"expires_in":   int64(s.cfg.lifetime / time.Second),
	}
	if req.GrantType == "refresh_token" && !s.cfg.rotate {
		// Rotation off: the presented refresh token stays valid.
		refresh = form.Get("refresh_token")
	} else {
		s.mu.Lock()
		s.refresh[refresh] = client.ID
		s.mu.Unlock()
	}
	grant["refresh_token"] = refresh
	if scope := form.Get("scope"); scope != "" {
		grant["scope"] = scope
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(grant)
}

// popCode removes and returns one authorization code: codes are
// single-use.
func (s *Server) popCode(code string) (pendingCode, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, ok := s.codes[code]
	if ok {
		delete(s.codes, code)
	}
	return pending, ok
}

// lookupClient finds a client by ID, accepting the QueryEscape'd form
// a client_secret_basic header carries.
func (s *Server) lookupClient(id string) (RegisteredClient, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, client := range s.clients {
		if client.ID == id || client.ID == unescape(id) {
			return client, true
		}
	}
	return RegisteredClient{}, false
}

func (s *Server) clientAllowsRedirect(client RegisteredClient, redirect string) bool {
	if len(client.RedirectURIs) == 0 {
		return true
	}
	for _, registered := range client.RedirectURIs {
		if registered == redirect {
			return true
		}
	}
	return false
}

// clientCredentials extracts the presented client identity: Basic
// auth when present, otherwise the form fields.
func clientCredentials(r *http.Request, form url.Values) (id, secret string, viaBasic bool) {
	if basicID, basicSecret, ok := r.BasicAuth(); ok && basicID != "" {
		return unescape(basicID), unescape(basicSecret), true
	}
	return form.Get("client_id"), form.Get("client_secret"), false
}

// secretMatches accepts the raw secret (client_secret_post) or its
// QueryEscape'd form (client_secret_basic).
func secretMatches(want, got string, viaBasic bool) bool {
	if got == "" {
		return false
	}
	if viaBasic {
		return got == want || got == url.QueryEscape(want)
	}
	return got == want
}

func (s *Server) record(req Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
}

func writeError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

func s256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomHex() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

func unescape(s string) string {
	if out, err := url.QueryUnescape(s); err == nil {
		return out
	}
	return s
}

// maxBody bounds one fixture request body.
const maxBody = 1 << 20
