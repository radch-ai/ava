package mcpauth

// Protocol layer: state generation, authorization-URL construction with
// PKCE S256 and the resource parameter, code exchange, and refresh —
// against the oauthtest fixture for real flows and plain TLS servers for
// hostile response shapes.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/internal/oauthtest"
)

const (
	testResource = "https://mcp.example/mcp"
	testVerifier = "protocol-verifier-012345678901234567890123456789"
)

// parseRedirect splits a redirect Location into its query values.
func parseRedirect(location string) (url.Values, error) {
	u, err := url.Parse(location)
	if err != nil {
		return nil, err
	}
	return u.Query(), nil
}

// runAuthorization drives consent on the fixture and returns the callback
// query of the redirect Location.
func runAuthorization(t *testing.T, as *oauthtest.Server, md *ServerMetadata, client *ClientSetup, verifier, resource string, scopes []string) (url.Values, string) {
	t.Helper()
	state, err := NewState()
	if err != nil {
		t.Fatalf("NewState error = %v", err)
	}
	authorizeURL := AuthorizeURL(md, client.ClientID, testCallbackURL, state, verifier, resource, scopes)
	q, err := parseRedirect(as.Consent(t, authorizeURL))
	if err != nil {
		t.Fatalf("consent redirect: %v", err)
	}
	if q.Get("state") != state {
		t.Fatalf("redirect state = %q, want %q", q.Get("state"), state)
	}
	if q.Get("iss") != as.URL {
		t.Fatalf("redirect iss = %q, want %q", q.Get("iss"), as.URL)
	}
	return q, state
}

func TestNewState(t *testing.T) {
	one, err := NewState()
	if err != nil {
		t.Fatalf("NewState error = %v", err)
	}
	two, err := NewState()
	if err != nil {
		t.Fatalf("NewState error = %v", err)
	}
	if one == two {
		t.Fatalf("states identical: %q", one)
	}
	if len(one) != 43 { // 256 bits, base64url without padding
		t.Fatalf("state length = %d, want 43", len(one))
	}
	if strings.ContainsAny(one, "+/=") {
		t.Fatalf("state %q is not unpadded base64url", one)
	}
	raw, err := base64.RawURLEncoding.DecodeString(one)
	if err != nil || len(raw) != 32 {
		t.Fatalf("state decodes to %d bytes (%v), want 32", len(raw), err)
	}
}

func TestAuthorizeURLParameters(t *testing.T) {
	md := &ServerMetadata{
		Issuer:                "https://auth.example",
		AuthorizationEndpoint: "https://auth.example/authorize",
		TokenEndpoint:         "https://auth.example/token",
	}
	got := AuthorizeURL(md, "client-1", testCallbackURL, "state-1", testVerifier, testResource, []string{"mcp:tools", "email"})
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("AuthorizeURL = %q: %v", got, err)
	}
	if u.Scheme+"://"+u.Host+u.Path != "https://auth.example/authorize" {
		t.Fatalf("authorization endpoint = %q", u.String())
	}
	q := u.Query()
	for param, want := range map[string]string{
		"response_type":         "code",
		"client_id":             "client-1",
		"redirect_uri":          testCallbackURL,
		"state":                 "state-1",
		"resource":              testResource,
		"scope":                 "mcp:tools email",
		"code_challenge_method": "S256",
	} {
		if q.Get(param) != want {
			t.Errorf("%s = %q, want %q", param, q.Get(param), want)
		}
	}
	sum := sha256.Sum256([]byte(testVerifier))
	if q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Errorf("code_challenge = %q, want S256 of the verifier", q.Get("code_challenge"))
	}
}

func TestAuthorizeURLOmitsScopeWhenEmpty(t *testing.T) {
	md := &ServerMetadata{AuthorizationEndpoint: "https://auth.example/authorize"}
	u, err := url.Parse(AuthorizeURL(md, "client-1", testCallbackURL, "state-1", testVerifier, testResource, nil))
	if err != nil {
		t.Fatalf("AuthorizeURL parse: %v", err)
	}
	if _, ok := u.Query()["scope"]; ok {
		t.Fatal("scope present without requested scopes")
	}
}

func TestExchangeCodeWithFixture(t *testing.T) {
	as := oauthtest.Start(t)
	md := fixtureMetadata(t, as)
	client, err := RegisterClient(context.Background(), md, testCallbackURL, "web", as.Client())
	if err != nil {
		t.Fatalf("RegisterClient error = %v", err)
	}
	q, _ := runAuthorization(t, as, md, client, testVerifier, testResource, []string{"mcp:tools"})
	grant, err := ExchangeCode(context.Background(), md, client, q.Get("code"), testVerifier, testCallbackURL, testResource, as.Client())
	if err != nil {
		t.Fatalf("ExchangeCode error = %v", err)
	}
	if grant.AccessToken == "" {
		t.Fatal("access_token empty")
	}
	if !as.IsValidAccessToken(grant.AccessToken) {
		t.Fatal("access token not valid on the fixture")
	}
	if grant.TokenType != "Bearer" {
		t.Fatalf("token_type = %q, want Bearer", grant.TokenType)
	}
	if grant.RefreshToken == "" {
		t.Fatal("refresh_token empty")
	}
	if grant.ExpiresIn != 3600 {
		t.Fatalf("expires_in = %d, want 3600", grant.ExpiresIn)
	}
	if grant.Scope != "" {
		t.Fatalf("scope = %q, want empty (not sent)", grant.Scope)
	}
	tokens := as.AccessTokens()
	if len(tokens) == 0 || tokens[len(tokens)-1] != grant.AccessToken {
		t.Fatalf("AccessTokens = %v, want %q last", tokens, grant.AccessToken)
	}

	reqs := as.Requests()
	var authorize, token *oauthtest.Request
	for i := range reqs {
		switch reqs[i].Path {
		case "/authorize":
			authorize = &reqs[i]
		case "/token":
			token = &reqs[i]
		}
	}
	if authorize == nil || token == nil {
		t.Fatalf("requests = %+v, want /authorize and /token", reqs)
	}
	if authorize.ClientID != client.ClientID || authorize.Resource != testResource || authorize.Scope != "mcp:tools" || !authorize.HasCodeVerifier {
		t.Fatalf("authorize request = %+v", *authorize)
	}
	if token.GrantType != "authorization_code" || token.ClientID != client.ClientID || token.Resource != testResource || !token.HasCodeVerifier {
		t.Fatalf("token request = %+v", *token)
	}
	if token.HasClientSecret {
		t.Fatal("method none must not send a client secret")
	}
}

func TestExchangeCodeRejectsWrongVerifier(t *testing.T) {
	as := oauthtest.Start(t)
	md := fixtureMetadata(t, as)
	client, err := RegisterClient(context.Background(), md, testCallbackURL, "web", as.Client())
	if err != nil {
		t.Fatalf("RegisterClient error = %v", err)
	}
	q, _ := runAuthorization(t, as, md, client, testVerifier, testResource, nil)
	_, err = ExchangeCode(context.Background(), md, client, q.Get("code"), testVerifier+"-wrong", testCallbackURL, testResource, as.Client())
	if err == nil {
		t.Fatal("ExchangeCode error = nil, want exchange_rejected")
	}
	assertCode(t, err, CodeExchangeRejected)
	reqs := as.Requests()
	if len(reqs) == 0 || reqs[len(reqs)-1].Path != "/token" || reqs[len(reqs)-1].ErrorCode == "" {
		t.Fatalf("last request = %+v, want failed /token with an error code", reqs[len(reqs)-1])
	}
}

func TestExchangeCodeWithSuppliedBasicClient(t *testing.T) {
	as := oauthtest.Start(t, oauthtest.WithStaticClient("app-1", "topsecret"))
	md := fixtureMetadata(t, as)
	client, err := SuppliedClient(md, "app-1", "topsecret")
	if err != nil {
		t.Fatalf("SuppliedClient error = %v", err)
	}
	if client.TokenEndpointAuthMethod != "client_secret_basic" {
		t.Fatalf("auth method = %q, want client_secret_basic", client.TokenEndpointAuthMethod)
	}
	q, _ := runAuthorization(t, as, md, client, testVerifier, testResource, nil)
	grant, err := ExchangeCode(context.Background(), md, client, q.Get("code"), testVerifier, testCallbackURL, testResource, as.Client())
	if err != nil {
		t.Fatalf("ExchangeCode error = %v", err)
	}
	if !as.IsValidAccessToken(grant.AccessToken) {
		t.Fatal("access token not valid")
	}
	for _, req := range as.Requests() {
		if req.Path == "/token" && req.ClientID == "app-1" && !req.HasClientSecret {
			t.Fatalf("token request = %+v, want client secret via basic auth", req)
		}
	}
}

func TestExchangeCodeWithPostMethodClient(t *testing.T) {
	as := oauthtest.Start(t, oauthtest.WithMetadataVariant(func(doc map[string]any) {
		doc["token_endpoint_auth_methods_supported"] = []any{"client_secret_post"}
	}))
	md := fixtureMetadata(t, as)
	client, err := RegisterClient(context.Background(), md, testCallbackURL, "web", as.Client())
	if err != nil {
		t.Fatalf("RegisterClient error = %v", err)
	}
	if client.TokenEndpointAuthMethod != "client_secret_post" {
		t.Fatalf("auth method = %q, want client_secret_post", client.TokenEndpointAuthMethod)
	}
	q, _ := runAuthorization(t, as, md, client, testVerifier, testResource, nil)
	grant, err := ExchangeCode(context.Background(), md, client, q.Get("code"), testVerifier, testCallbackURL, testResource, as.Client())
	if err != nil {
		t.Fatalf("ExchangeCode error = %v", err)
	}
	if !as.IsValidAccessToken(grant.AccessToken) {
		t.Fatal("access token not valid")
	}
	for _, req := range as.Requests() {
		if req.Path == "/token" && !req.HasClientSecret {
			t.Fatalf("token request = %+v, want client secret in the body", req)
		}
	}
}

// A token request carries exactly one client authentication method:
// Basic clients keep their identity out of the form body, and a secret
// method without a secret is refused before any request.
func TestTokenRequestUsesOneClientAuthenticationMethod(t *testing.T) {
	t.Run("basic header only", func(t *testing.T) {
		var (
			form        url.Values
			basicID     string
			basicSecret string
		)
		md, srv := fakeTokenServer(t, func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse form: %v", err)
			}
			form = r.PostForm
			basicID, basicSecret, _ = r.BasicAuth()
			tokenBody(w, `{"access_token":"at-1","token_type":"Bearer","expires_in":60}`)
		})
		client := &ClientSetup{ClientID: "app-1", ClientSecret: "s3cr3t", TokenEndpointAuthMethod: authMethodBasic}
		if _, err := ExchangeCode(context.Background(), md, client, "code", testVerifier, testCallbackURL, testResource, srv.Client()); err != nil {
			t.Fatalf("ExchangeCode error = %v", err)
		}
		if form.Has("client_id") || form.Has("client_secret") {
			t.Fatalf("basic auth repeated in the form body: %v", form)
		}
		if basicID != "app-1" || basicSecret != "s3cr3t" {
			t.Fatalf("basic auth = %q %q", basicID, basicSecret)
		}
	})

	t.Run("secret methods need a secret", func(t *testing.T) {
		for _, method := range []string{authMethodBasic, authMethodPost} {
			t.Run(method, func(t *testing.T) {
				var calls atomic.Int32
				md, srv := fakeTokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					tokenBody(w, `{"access_token":"at-1","token_type":"Bearer"}`)
				})
				client := &ClientSetup{ClientID: "app-1", TokenEndpointAuthMethod: method}
				_, err := ExchangeCode(context.Background(), md, client, "code", testVerifier, testCallbackURL, testResource, srv.Client())
				assertCode(t, err, CodeInvalidRequest)
				if calls.Load() != 0 {
					t.Fatalf("%s without a secret reached the provider", method)
				}
			})
		}
	})
}

func TestRefreshGrantRotation(t *testing.T) {
	as := oauthtest.Start(t)
	md := fixtureMetadata(t, as)
	client, err := RegisterClient(context.Background(), md, testCallbackURL, "web", as.Client())
	if err != nil {
		t.Fatalf("RegisterClient error = %v", err)
	}
	q, _ := runAuthorization(t, as, md, client, testVerifier, testResource, nil)
	grant, err := ExchangeCode(context.Background(), md, client, q.Get("code"), testVerifier, testCallbackURL, testResource, as.Client())
	if err != nil {
		t.Fatalf("ExchangeCode error = %v", err)
	}

	refreshed, err := RefreshGrant(context.Background(), md, client, grant.RefreshToken, testResource, as.Client())
	if err != nil {
		t.Fatalf("RefreshGrant error = %v", err)
	}
	if !as.IsValidAccessToken(refreshed.AccessToken) {
		t.Fatal("refreshed access token not valid")
	}
	if refreshed.RefreshToken == "" || refreshed.RefreshToken == grant.RefreshToken {
		t.Fatalf("refresh_token = %q, want rotation from %q", refreshed.RefreshToken, grant.RefreshToken)
	}
	if as.RefreshCount() != 1 {
		t.Fatalf("RefreshCount = %d, want 1", as.RefreshCount())
	}
	for _, req := range as.Requests() {
		if req.Path == "/token" && req.GrantType == "refresh_token" && req.Resource != testResource {
			t.Fatalf("refresh request = %+v, want resource %q", req, testResource)
		}
	}

	// The rotated-away refresh token is dead.
	_, err = RefreshGrant(context.Background(), md, client, grant.RefreshToken, testResource, as.Client())
	if err == nil {
		t.Fatal("RefreshGrant with consumed token error = nil, want refresh_rejected")
	}
	assertCode(t, err, CodeRefreshRejected)

	// The replacement refreshes again.
	if _, err := RefreshGrant(context.Background(), md, client, refreshed.RefreshToken, testResource, as.Client()); err != nil {
		t.Fatalf("RefreshGrant with rotated token error = %v", err)
	}
	if as.RefreshCount() != 2 {
		t.Fatalf("RefreshCount = %d, want 2", as.RefreshCount())
	}
}

func TestRefreshGrantWithoutRotation(t *testing.T) {
	as := oauthtest.Start(t, oauthtest.WithRefreshRotation(false))
	md := fixtureMetadata(t, as)
	client, err := RegisterClient(context.Background(), md, testCallbackURL, "web", as.Client())
	if err != nil {
		t.Fatalf("RegisterClient error = %v", err)
	}
	q, _ := runAuthorization(t, as, md, client, testVerifier, testResource, nil)
	grant, err := ExchangeCode(context.Background(), md, client, q.Get("code"), testVerifier, testCallbackURL, testResource, as.Client())
	if err != nil {
		t.Fatalf("ExchangeCode error = %v", err)
	}
	first, err := RefreshGrant(context.Background(), md, client, grant.RefreshToken, testResource, as.Client())
	if err != nil {
		t.Fatalf("RefreshGrant error = %v", err)
	}
	if first.RefreshToken != grant.RefreshToken {
		t.Fatalf("refresh_token = %q, want the original %q retained", first.RefreshToken, grant.RefreshToken)
	}
	if _, err := RefreshGrant(context.Background(), md, client, grant.RefreshToken, testResource, as.Client()); err != nil {
		t.Fatalf("second RefreshGrant error = %v", err)
	}
	if as.RefreshCount() != 2 {
		t.Fatalf("RefreshCount = %d, want 2", as.RefreshCount())
	}
}

// fakeTokenServer runs a TLS server whose /token answers with the given
// handler; the metadata points at it.
func fakeTokenServer(t *testing.T, handler http.HandlerFunc) (*ServerMetadata, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/token", handler)
	md := &ServerMetadata{
		Issuer:                srv.URL,
		AuthorizationEndpoint: srv.URL + "/authorize",
		TokenEndpoint:         srv.URL + "/token",
	}
	return md, srv
}

func tokenBody(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

func TestExchangeCodeResponseValidation(t *testing.T) {
	const canary = "provider-secret-canary"
	for name, handle := range map[string]http.HandlerFunc{
		"server error": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"server_error","secret":"` + canary + `"}`))
		},
		"oversized body": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"filler":"` + strings.Repeat("x", 2<<20) + `","access_token":"t"}`))
		},
		"wrong media type": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(`{"access_token":"t","token_type":"Bearer"}`))
		},
		"not json": func(w http.ResponseWriter, _ *http.Request) {
			tokenBody(w, `token went boom`)
		},
		"missing access token": func(w http.ResponseWriter, _ *http.Request) {
			tokenBody(w, `{"token_type":"Bearer"}`)
		},
		"wrong token type": func(w http.ResponseWriter, _ *http.Request) {
			tokenBody(w, `{"access_token":"t","token_type":"basic"}`)
		},
		"missing token type": func(w http.ResponseWriter, _ *http.Request) {
			tokenBody(w, `{"access_token":"t"}`)
		},
		"bad expires_in type": func(w http.ResponseWriter, _ *http.Request) {
			tokenBody(w, `{"access_token":"t","expires_in":"soon"}`)
		},
		"expires_in overflow": func(w http.ResponseWriter, _ *http.Request) {
			tokenBody(w, `{"access_token":"t","expires_in":99999999999999999999}`)
		},
		"expires_in beyond any lifetime": func(w http.ResponseWriter, _ *http.Request) {
			tokenBody(w, `{"access_token":"t","expires_in":10000000000}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			md, srv := fakeTokenServer(t, handle)
			client := &ClientSetup{ClientID: "client-1", TokenEndpointAuthMethod: "none"}
			_, err := ExchangeCode(context.Background(), md, client, "code-1", testVerifier, testCallbackURL, testResource, srv.Client())
			if err == nil {
				t.Fatal("ExchangeCode error = nil, want protocol error")
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatal("error text leaks response body")
			}
			switch name {
			case "server error":
				assertCode(t, err, CodeExchangeRejected)
			case "oversized body":
				assertCode(t, err, CodeResponseTooLarge)
			default:
				assertCode(t, err, CodeInvalidResponse)
			}
		})
	}
}

func TestExchangeCodeAcceptsStringExpiresInAndLowercaseBearer(t *testing.T) {
	md, srv := fakeTokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		tokenBody(w, `{"access_token":"t","token_type":"bearer","expires_in":"120"}`)
	})
	client := &ClientSetup{ClientID: "client-1", TokenEndpointAuthMethod: "none"}
	grant, err := ExchangeCode(context.Background(), md, client, "code-1", testVerifier, testCallbackURL, testResource, srv.Client())
	if err != nil {
		t.Fatalf("ExchangeCode error = %v", err)
	}
	if grant.ExpiresIn != 120 {
		t.Fatalf("expires_in = %d, want 120", grant.ExpiresIn)
	}
	if grant.TokenType != "bearer" {
		t.Fatalf("token_type = %q", grant.TokenType)
	}
}

func TestTokenRequestsNeverFollowRedirects(t *testing.T) {
	var leaks atomic.Int32
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/leak")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/leak", func(w http.ResponseWriter, _ *http.Request) {
		leaks.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	md := &ServerMetadata{Issuer: srv.URL, AuthorizationEndpoint: srv.URL + "/authorize", TokenEndpoint: srv.URL + "/token"}
	client := &ClientSetup{ClientID: "client-1", TokenEndpointAuthMethod: "none"}
	if _, err := ExchangeCode(context.Background(), md, client, "code-1", testVerifier, testCallbackURL, testResource, srv.Client()); err == nil {
		t.Fatal("ExchangeCode error = nil, want rejection")
	} else {
		assertCode(t, err, CodeExchangeRejected)
	}
	if _, err := RefreshGrant(context.Background(), md, client, "rt-1", testResource, srv.Client()); err == nil {
		t.Fatal("RefreshGrant error = nil, want rejection")
	} else {
		assertCode(t, err, CodeRefreshRejected)
	}
	if leaks.Load() != 0 {
		t.Fatalf("redirect followed %d times", leaks.Load())
	}
}

func TestRefreshGrantErrorCodes(t *testing.T) {
	md, srv := fakeTokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	})
	client := &ClientSetup{ClientID: "client-1", TokenEndpointAuthMethod: "none"}
	_, err := RefreshGrant(context.Background(), md, client, "rt-1", testResource, srv.Client())
	if err == nil {
		t.Fatal("RefreshGrant error = nil, want refresh_rejected")
	}
	assertCode(t, err, CodeRefreshRejected)
	if err.Error() != "oauth: refresh_rejected" {
		t.Fatalf("error text = %q", err.Error())
	}
}

func TestExchangeCodeInputValidation(t *testing.T) {
	md, srv := fakeTokenServer(t, func(w http.ResponseWriter, _ *http.Request) {
		tokenBody(w, `{"access_token":"t"}`)
	})
	client := &ClientSetup{ClientID: "client-1", TokenEndpointAuthMethod: "none"}
	if _, err := ExchangeCode(context.Background(), md, client, "", testVerifier, testCallbackURL, testResource, srv.Client()); err == nil {
		t.Fatal("empty code accepted")
	}
	if _, err := ExchangeCode(context.Background(), md, client, "code", "", testCallbackURL, testResource, srv.Client()); err == nil {
		t.Fatal("empty verifier accepted")
	}
	if _, err := RefreshGrant(context.Background(), md, client, "", testResource, srv.Client()); err == nil {
		t.Fatal("empty refresh token accepted")
	}
}

func TestProtocolErrorText(t *testing.T) {
	for code, want := range map[string]string{
		CodeInvalidMetadata:      "oauth: invalid_metadata",
		CodeIssuerMismatch:       "oauth: issuer_mismatch",
		CodePKCEUnsupported:      "oauth: pkce_unsupported",
		CodeRegistrationRejected: "oauth: registration_rejected",
		CodeExchangeRejected:     "oauth: exchange_rejected",
		CodeRefreshRejected:      "oauth: refresh_rejected",
		CodeInvalidResponse:      "oauth: invalid_response",
		CodeNetwork:              "oauth: network",
		CodeResponseTooLarge:     "oauth: response_too_large",
		CodeInvalidRequest:       "oauth: invalid_request",
	} {
		if got := (&ProtocolError{Code: code}).Error(); got != want {
			t.Errorf("ProtocolError{%s}.Error() = %q, want %q", code, got, want)
		}
	}
}

func TestExchangeCodeNetworkFailure(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	client := &http.Client{Transport: &http.Transport{}}
	md := &ServerMetadata{Issuer: srv.URL, AuthorizationEndpoint: srv.URL + "/authorize", TokenEndpoint: srv.URL + "/token"}
	srv.Close() // nothing listens anymore
	setup := &ClientSetup{ClientID: "client-1", TokenEndpointAuthMethod: "none"}
	_, err := ExchangeCode(context.Background(), md, setup, "code-1", testVerifier, testCallbackURL, testResource, client)
	if err == nil {
		t.Fatal("ExchangeCode error = nil, want network")
	}
	assertCode(t, err, CodeNetwork)
}

func TestTokenLifetimeIsObservable(t *testing.T) {
	as := oauthtest.Start(t, oauthtest.WithTokenLifetime(150*time.Millisecond))
	md := fixtureMetadata(t, as)
	client, err := RegisterClient(context.Background(), md, testCallbackURL, "web", as.Client())
	if err != nil {
		t.Fatalf("RegisterClient error = %v", err)
	}
	q, _ := runAuthorization(t, as, md, client, testVerifier, testResource, nil)
	grant, err := ExchangeCode(context.Background(), md, client, q.Get("code"), testVerifier, testCallbackURL, testResource, as.Client())
	if err != nil {
		t.Fatalf("ExchangeCode error = %v", err)
	}
	if grant.ExpiresIn != 0 {
		t.Fatalf("expires_in = %d, want 0 (150ms truncates to zero seconds)", grant.ExpiresIn)
	}
	if !as.IsValidAccessToken(grant.AccessToken) {
		t.Fatal("fresh token must be valid")
	}
	time.Sleep(200 * time.Millisecond)
	if as.IsValidAccessToken(grant.AccessToken) {
		t.Fatal("expired token still valid")
	}
}
