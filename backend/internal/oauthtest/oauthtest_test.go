package oauthtest

// Fixture self-tests driving the server with plain HTTP clients: the
// metadata documents, the consent/deny redirect contract, token
// issuance/expiry, and request recording. Protocol-level behavior is
// covered by the mcpauth package's tests against this fixture.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

const (
	fixtureCallback = "https://ava.example/api/mcp/oauth/callback"
	fixtureVerifier = "fixture-verifier-012345678901234567890123456789"
	fixtureResource = "https://mcp.example"
)

// authorizeQuery builds a minimal valid authorize URL query.
func authorizeQuery(clientID string) url.Values {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", fixtureCallback)
	q.Set("state", "state-1")
	q.Set("resource", fixtureResource)
	sum := sha256.Sum256([]byte(fixtureVerifier))
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	q.Set("scope", "mcp:tools")
	return q
}

func getJSON(t *testing.T, s *Server, path string) map[string]any {
	t.Helper()
	return getJSONAt(t, s, s.URL+path)
}

// getJSONAt fetches one absolute URL and decodes its JSON document.
func getJSONAt(t *testing.T, s *Server, rawURL string) map[string]any {
	t.Helper()
	resp, err := s.Client().Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d", rawURL, resp.StatusCode)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("GET %s decode: %v", rawURL, err)
	}
	return doc
}

// exchange posts one token request; the secret may be empty for a
// method-none client.
func exchange(t *testing.T, s *Server, form url.Values, secret string) (map[string]any, int) {
	t.Helper()
	payload := cloneValues(form)
	if secret != "" {
		// A Basic-authenticated request carries no client identity in
		// the form (RFC 6749 §2.3).
		payload.Del("client_id")
		payload.Del("client_secret")
	}
	req, err := http.NewRequest(http.MethodPost, s.URL+"/token", strings.NewReader(payload.Encode()))
	if err != nil {
		t.Fatalf("token request: %v", err)
	}
	if secret != "" {
		req.SetBasicAuth(form.Get("client_id"), secret)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.Client().Do(req)
	if err != nil {
		t.Fatalf("token request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("token body decode: %v (%s)", err, body)
	}
	return doc, resp.StatusCode
}

func codeForm(code string) url.Values {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("code_verifier", fixtureVerifier)
	form.Set("redirect_uri", fixtureCallback)
	form.Set("client_id", "app-1")
	form.Set("resource", fixtureResource)
	return form
}

func TestFixtureServesMetadata(t *testing.T) {
	s := Start(t)
	doc := getJSON(t, s, "/.well-known/oauth-authorization-server")
	if doc["issuer"] != s.URL {
		t.Fatalf("issuer = %v, want %s", doc["issuer"], s.URL)
	}
	for _, key := range []string{"authorization_endpoint", "token_endpoint", "registration_endpoint", "scopes_supported"} {
		if _, ok := doc[key]; !ok {
			t.Fatalf("metadata missing %s: %v", key, doc)
		}
	}
	if methods, _ := doc["token_endpoint_auth_methods_supported"].([]any); len(methods) != 3 {
		t.Fatalf("token_endpoint_auth_methods_supported = %v", methods)
	}
	if v, _ := doc["authorization_response_iss_parameter_supported"].(bool); !v {
		t.Fatal("authorization_response_iss_parameter_supported not true")
	}
	if v, _ := doc["client_id_metadata_document_supported"].(bool); !v {
		t.Fatal("client_id_metadata_document_supported not true")
	}

	oidc := Start(t, WithOIDCDiscoveryOnly())
	getJSON(t, oidc, "/.well-known/openid-configuration")
	resp, err := oidc.Client().Get(oidc.URL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatalf("rfc8414 route: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("oidc-only rfc8414 status = %d, want 404", resp.StatusCode)
	}

	noreg := Start(t, WithoutRegistration())
	doc = getJSON(t, noreg, "/.well-known/oauth-authorization-server")
	if _, ok := doc["registration_endpoint"]; ok {
		t.Fatalf("registration_endpoint = %v, want omitted", doc["registration_endpoint"])
	}
}

func TestFixtureIssuerPathMetadata(t *testing.T) {
	s := Start(t, WithIssuerPath("/tenant"))
	if !strings.HasSuffix(s.URL, "/tenant") {
		t.Fatalf("issuer = %q, want /tenant suffix", s.URL)
	}
	origin := strings.TrimSuffix(s.URL, "/tenant")
	for _, path := range []string{
		origin + "/.well-known/oauth-authorization-server/tenant",
		origin + "/.well-known/openid-configuration/tenant",
		s.URL + "/.well-known/openid-configuration",
	} {
		doc := getJSONAt(t, s, path)
		if doc["issuer"] != s.URL {
			t.Fatalf("%s issuer = %v, want %s", path, doc["issuer"], s.URL)
		}
	}
}

func TestFixtureConsentAndDeny(t *testing.T) {
	s := Start(t, WithStaticClient("app-1", ""))
	authorizeURL := s.URL + "/authorize?" + authorizeQuery("app-1").Encode()

	location, err := url.Parse(s.Consent(t, authorizeURL))
	if err != nil {
		t.Fatalf("consent location: %v", err)
	}
	q := location.Query()
	if location.Scheme+"://"+location.Host+location.Path != fixtureCallback {
		t.Fatalf("location = %q, want the callback", location.String())
	}
	if q.Get("code") == "" || q.Get("state") != "state-1" || q.Get("iss") != s.URL {
		t.Fatalf("consent query = %v", q)
	}

	denied, err := url.Parse(s.Deny(t, authorizeURL))
	if err != nil {
		t.Fatalf("deny location: %v", err)
	}
	if denied.Query().Get("error") != "access_denied" || denied.Query().Get("state") != "state-1" {
		t.Fatalf("deny query = %v", denied.Query())
	}
	if denied.Query().Get("code") != "" {
		t.Fatalf("deny returned a code: %v", denied.Query())
	}

	reqs := s.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (consent and deny)", len(reqs))
	}
	for _, req := range reqs {
		if req.Path != "/authorize" || req.ClientID != "app-1" || req.Resource != fixtureResource || req.Scope != "mcp:tools" || !req.HasCodeVerifier {
			t.Fatalf("authorize request = %+v", req)
		}
	}
}

func TestFixtureAuthorizeRejectsInvalidRequests(t *testing.T) {
	const docClient = "https://doc.example/client.json"
	s := Start(t, WithClientIDMetadataDocument(docClient, fixtureCallback))
	base := authorizeQuery(docClient)
	for name, mutate := range map[string]func(url.Values){
		"wrong response_type":   func(q url.Values) { q.Set("response_type", "token") },
		"unknown client":        func(q url.Values) { q.Set("client_id", "app-2") },
		"unregistered redirect": func(q url.Values) { q.Set("redirect_uri", "https://evil.example/cb") },
		"empty state":           func(q url.Values) { q.Set("state", "") },
		"no challenge":          func(q url.Values) { q.Del("code_challenge") },
		"plain method":          func(q url.Values) { q.Set("code_challenge_method", "plain") },
	} {
		t.Run(name, func(t *testing.T) {
			q := cloneValues(base)
			mutate(q)
			resp, err := s.Client().Get(s.URL + "/authorize?" + q.Encode())
			if err != nil {
				t.Fatalf("authorize request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			_, _ = io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("authorize status = %d, want 400", resp.StatusCode)
			}
		})
	}
}

func cloneValues(v url.Values) url.Values {
	out := url.Values{}
	for key, values := range v {
		out[key] = append([]string(nil), values...)
	}
	return out
}

func TestFixtureTokenExchange(t *testing.T) {
	s := Start(t, WithStaticClient("app-1", "topsecret"))
	location, err := url.Parse(s.Consent(t, s.URL+"/authorize?"+authorizeQuery("app-1").Encode()))
	if err != nil {
		t.Fatalf("consent location: %v", err)
	}
	grant, status := exchange(t, s, codeForm(location.Query().Get("code")), "topsecret")
	if status != http.StatusOK {
		t.Fatalf("token status = %d: %v", status, grant)
	}
	access, _ := grant["access_token"].(string)
	if access == "" || !s.IsValidAccessToken(access) {
		t.Fatalf("access token %q not valid", access)
	}
	if grant["token_type"] != "Bearer" || grant["expires_in"].(float64) != 3600 {
		t.Fatalf("grant = %v", grant)
	}
	if refresh, _ := grant["refresh_token"].(string); refresh == "" {
		t.Fatal("refresh_token missing")
	}
	if tokens := s.AccessTokens(); len(tokens) != 1 || tokens[0] != access {
		t.Fatalf("AccessTokens = %v, want [%s]", tokens, access)
	}

	// Unknown codes fail with a recorded error code.
	form := codeForm("ac_unknown")
	_, status = exchange(t, s, form, "topsecret")
	if status != http.StatusBadRequest {
		t.Fatalf("unknown code status = %d, want 400", status)
	}
	reqs := s.Requests()
	last := reqs[len(reqs)-1]
	if last.Path != "/token" || last.ErrorCode != "invalid_grant" || !last.HasClientSecret {
		t.Fatalf("last token request = %+v", last)
	}

	// A wrong secret fails client authentication.
	_, status = exchange(t, s, codeForm("ac_unknown"), "wrong")
	if status != http.StatusBadRequest {
		t.Fatalf("wrong secret status = %d, want 400", status)
	}
}

// The fixture enforces one client authentication method per request and
// binds an authorization code to the resource its authorize request
// carried, so a broken client cannot pass unnoticed.
func TestFixtureRejectsDuplicateAuthAndWrongResource(t *testing.T) {
	s := Start(t, WithStaticClient("app-1", "topsecret"))
	consent := func() string {
		loc, err := url.Parse(s.Consent(t, s.URL+"/authorize?"+authorizeQuery("app-1").Encode()))
		if err != nil {
			t.Fatalf("consent location: %v", err)
		}
		return loc.Query().Get("code")
	}
	send := func(form url.Values, secret string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, s.URL+"/token", strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatalf("token request: %v", err)
		}
		if secret != "" {
			req.SetBasicAuth("app-1", secret)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := s.Client().Do(req)
		if err != nil {
			t.Fatalf("token request failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		var doc map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&doc)
		code, _ := doc["error"].(string)
		return resp.StatusCode, code
	}
	// post is a well-behaved Basic client: no identity in the form.
	post := func(form url.Values, secret string) (int, string) {
		payload := cloneValues(form)
		payload.Del("client_id")
		payload.Del("client_secret")
		return send(payload, secret)
	}

	// Basic plus a form identity is two methods in one request.
	if status, code := send(codeForm(consent()), "topsecret"); status != http.StatusBadRequest || code != "invalid_request" {
		t.Fatalf("dual auth = %d %q, want 400 invalid_request", status, code)
	}

	// The code belongs to the resource its authorize request named.
	wrong := codeForm(consent())
	wrong.Set("resource", "https://other.example")
	if status, code := post(wrong, "topsecret"); status != http.StatusBadRequest || code != "invalid_grant" {
		t.Fatalf("resource mismatch = %d %q, want 400 invalid_grant", status, code)
	}
}

func TestFixtureRefreshRotationAndCounters(t *testing.T) {
	s := Start(t, WithStaticClient("app-1", ""))
	location, err := url.Parse(s.Consent(t, s.URL+"/authorize?"+authorizeQuery("app-1").Encode()))
	if err != nil {
		t.Fatalf("consent location: %v", err)
	}
	grant, status := exchange(t, s, codeForm(location.Query().Get("code")), "")
	if status != http.StatusOK {
		t.Fatalf("token status = %d: %v", status, grant)
	}
	first, _ := grant["refresh_token"].(string)

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", first)
	form.Set("client_id", "app-1")
	form.Set("resource", fixtureResource)
	refreshed, status := exchange(t, s, form, "")
	if status != http.StatusOK {
		t.Fatalf("refresh status = %d: %v", status, refreshed)
	}
	second, _ := refreshed["refresh_token"].(string)
	if second == "" || second == first {
		t.Fatalf("refresh_token = %q, want rotation from %q", second, first)
	}
	if s.RefreshCount() != 1 {
		t.Fatalf("RefreshCount = %d, want 1", s.RefreshCount())
	}
	// The rotated-away token is dead.
	form.Set("refresh_token", first)
	if _, status = exchange(t, s, form, ""); status != http.StatusBadRequest {
		t.Fatalf("consumed refresh status = %d, want 400", status)
	}
}

func TestFixtureTokenExpiry(t *testing.T) {
	s := Start(t, WithStaticClient("app-1", ""), WithTokenLifetime(120*time.Millisecond))
	location, err := url.Parse(s.Consent(t, s.URL+"/authorize?"+authorizeQuery("app-1").Encode()))
	if err != nil {
		t.Fatalf("consent location: %v", err)
	}
	grant, status := exchange(t, s, codeForm(location.Query().Get("code")), "")
	if status != http.StatusOK {
		t.Fatalf("token status = %d: %v", status, grant)
	}
	access, _ := grant["access_token"].(string)
	if !s.IsValidAccessToken(access) {
		t.Fatal("fresh token not valid")
	}
	time.Sleep(200 * time.Millisecond)
	if s.IsValidAccessToken(access) {
		t.Fatal("expired token still valid")
	}
}

// A server may issue a public PKCE client for a secret-method request
// (GitLab does); the fixture then authenticates that client without a
// secret and refuses one.
func TestFixtureIssuedAuthMethod(t *testing.T) {
	s := Start(t, WithIssuedAuthMethod("none"), WithMetadataVariant(func(doc map[string]any) {
		doc["token_endpoint_auth_methods_supported"] = []any{"client_secret_basic", "client_secret_post"}
	}))
	body := `{"client_name":"ava","redirect_uris":["` + fixtureCallback + `"],` +
		`"grant_types":["authorization_code","refresh_token"],"response_types":["code"],` +
		`"application_type":"native","token_endpoint_auth_method":"client_secret_post"}`
	resp, err := s.Client().Post(s.URL+"/register", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register status = %d, want 201", resp.StatusCode)
	}
	var answer map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		t.Fatalf("register decode: %v", err)
	}
	if answer["token_endpoint_auth_method"] != "none" || answer["require_pkce"] != true {
		t.Fatalf("registration answer = %v; want a public PKCE client", answer)
	}
	if _, ok := answer["client_secret"]; ok {
		t.Fatal("public client answer carries a secret")
	}
	clients := s.Clients()
	if len(clients) != 1 || clients[0].TokenEndpointAuthMethod != "none" || clients[0].Secret != "" {
		t.Fatalf("clients = %+v; want one method-none client without a secret", clients)
	}
	clientID, _ := answer["client_id"].(string)
	location, err := url.Parse(s.Consent(t, s.URL+"/authorize?"+authorizeQuery(clientID).Encode()))
	if err != nil {
		t.Fatalf("consent location: %v", err)
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", location.Query().Get("code"))
	form.Set("code_verifier", fixtureVerifier)
	form.Set("redirect_uri", fixtureCallback)
	form.Set("client_id", clientID)
	form.Set("resource", fixtureResource)
	// A secret for a public client is refused before the code is spent.
	if _, status := exchange(t, s, form, "secret-x"); status != http.StatusBadRequest {
		t.Fatalf("secret on a public client status = %d, want 400", status)
	}
	if grant, status := exchange(t, s, form, ""); status != http.StatusOK {
		t.Fatalf("token status = %d: %v", status, grant)
	}
}
