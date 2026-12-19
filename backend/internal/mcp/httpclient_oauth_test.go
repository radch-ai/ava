package mcp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/security"
)

// The managed-OAuth transport seam: the Bearer header is minted per
// request for the bound resource only, a token failure dispatches
// nothing, and the config rules keep one owner on the header.

// fixedTokens is a TokenSource with a scripted answer.
type fixedTokens struct {
	token string
	err   error
}

func (f *fixedTokens) Token(context.Context) (string, error) { return f.token, f.err }

// captureRT records the requests that reached the base transport.
type captureRT struct {
	status int
	calls  atomic.Int32
	header http.Header
}

func (c *captureRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	c.header = r.Header.Clone()
	return &http.Response{StatusCode: c.status, Body: http.NoBody, Header: http.Header{}}, nil
}

func newBoundRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func boundURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestTokenTransportInjectsBearerForBoundResourceOnly(t *testing.T) {
	bound := "https://mcp.example/mcp"
	capture := &captureRT{status: http.StatusOK}
	rt := &tokenRT{src: &fixedTokens{token: "tok-1"}, base: capture, bound: boundURL(t, bound)}

	req := newBoundRequest(t, bound)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if got := capture.header.Get("Authorization"); got != "Bearer tok-1" {
		t.Fatalf("Authorization = %q, want the minted Bearer token", got)
	}
	if req.Header.Get("Authorization") != "" {
		t.Fatal("the caller's request was mutated")
	}
	// Scheme and host compare case-insensitively; the path exactly.
	if _, err := rt.RoundTrip(newBoundRequest(t, "HTTPS://MCP.EXAMPLE/mcp")); err != nil {
		t.Fatalf("case-insensitive spelling of the bound resource refused: %v", err)
	}
	for _, other := range []string{
		"https://mcp.example/mcp/other",
		"https://mcp.example/other",
		"https://other.example/mcp",
		"https://mcp.example/mcp?api=1",
		"https://mcp.example/mcp?",
	} {
		if _, err := rt.RoundTrip(newBoundRequest(t, other)); !errors.Is(err, errTokenDestination) {
			t.Fatalf("request to %s = %v, want errTokenDestination", other, err)
		}
	}
	// The query is part of the resource identity, exactly as discovery
	// compares it: a resource bound with a query serves that query only.
	queryBound := &tokenRT{src: &fixedTokens{token: "tok-2"}, base: capture, bound: boundURL(t, "https://mcp.example/mcp?api=1")}
	if _, err := queryBound.RoundTrip(newBoundRequest(t, "https://mcp.example/mcp?api=1")); err != nil {
		t.Fatalf("same-query request to a query-bound resource refused: %v", err)
	}
	if _, err := queryBound.RoundTrip(newBoundRequest(t, bound)); !errors.Is(err, errTokenDestination) {
		t.Fatalf("query-less request to a query-bound resource = %v, want errTokenDestination", err)
	}
	if capture.calls.Load() != 3 {
		t.Fatalf("base transport dispatched %d requests, want 3", capture.calls.Load())
	}
}

// A token failure is an ordinary transport error: nothing is dispatched.
func TestTokenTransportDispatchesNothingWithoutAToken(t *testing.T) {
	capture := &captureRT{status: http.StatusOK}
	bound := "https://mcp.example/mcp"
	failing := &tokenRT{src: &fixedTokens{err: errors.New("refresh rejected")}, base: capture, bound: boundURL(t, bound)}
	if _, err := failing.RoundTrip(newBoundRequest(t, bound)); err == nil {
		t.Fatal("a token error was swallowed")
	}
	empty := &tokenRT{src: &fixedTokens{}, base: capture, bound: boundURL(t, bound)}
	if _, err := empty.RoundTrip(newBoundRequest(t, bound)); err == nil {
		t.Fatal("an empty token was sent")
	}
	if capture.calls.Load() != 0 {
		t.Fatalf("base transport dispatched %d unauthenticated requests", capture.calls.Load())
	}
}

// OAuth protocol clients are hardened against their own destination
// and require HTTPS.
func TestOAuthClientRequiresHTTPS(t *testing.T) {
	for _, destination := range []string{"http://auth.example.com/token", "auth.example.com", "ftp://auth.example.com"} {
		if _, err := OAuthClient(destination, false); err == nil {
			t.Fatalf("oauth endpoint %q accepted", destination)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	if _, err := OAuthClient(srv.URL, false); err == nil {
		t.Fatal("an http test server accepted as an https endpoint")
	}
}

// One owner per Authorization header, and the managed grant needs its
// generation; stdio has no OAuth at all.
func TestServerConfigAuthModeRules(t *testing.T) {
	source := &fixedTokens{token: "tok"}
	httpCfg := func(mutate func(*ServerConfig)) ServerConfig {
		cfg := ServerConfig{Transport: TransportHTTP, URL: "https://mcp.example/mcp"}
		if mutate != nil {
			mutate(&cfg)
		}
		return cfg
	}
	oauth := func(mutate func(*ServerConfig)) ServerConfig {
		return httpCfg(func(c *ServerConfig) {
			c.AuthMode, c.OAuthGeneration, c.Tokens = AuthModeOAuth, "gen-1", source
			if mutate != nil {
				mutate(c)
			}
		})
	}
	cases := []struct {
		name    string
		cfg     ServerConfig
		wantErr bool
	}{
		{name: "oauth with source and generation", cfg: oauth(nil)},
		{name: "oauth with other static headers", cfg: oauth(func(c *ServerConfig) {
			c.Headers = map[string]string{"X-Api-Version": "2"}
		})},
		{name: "oauth without a source", cfg: oauth(func(c *ServerConfig) { c.Tokens = nil }), wantErr: true},
		{name: "oauth without a generation", cfg: oauth(func(c *ServerConfig) { c.OAuthGeneration = "" }), wantErr: true},
		{name: "oauth with a static Authorization header", cfg: oauth(func(c *ServerConfig) {
			c.Headers = map[string]string{"authorization": "Bearer x"}
		}), wantErr: true},
		{name: "manual with a source", cfg: httpCfg(func(c *ServerConfig) { c.Tokens = source }), wantErr: true},
		{name: "manual with a generation", cfg: httpCfg(func(c *ServerConfig) { c.OAuthGeneration = "g" }), wantErr: true},
		{name: "unknown mode", cfg: httpCfg(func(c *ServerConfig) { c.AuthMode = "token" }), wantErr: true},
		{name: "stdio with oauth", cfg: ServerConfig{Transport: TransportStdio, Command: "x",
			AuthMode: AuthModeOAuth, OAuthGeneration: "g", Tokens: source}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatal("invalid config accepted")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("valid config rejected: %v", err)
			}
		})
	}
}

// The mode and generation are part of a connection's identity; the
// source instance is not.
func TestSameConfigBindsAuthModeAndGeneration(t *testing.T) {
	base := ServerConfig{Transport: TransportHTTP, URL: "https://mcp.example/mcp",
		AuthMode: AuthModeOAuth, OAuthGeneration: "gen-1", Tokens: &fixedTokens{token: "a"}}
	same := base
	same.Tokens = &fixedTokens{token: "b"}
	if !sameConfig(base, same) {
		t.Fatal("a second source for the same generation reads as a different connection")
	}
	other := base
	other.OAuthGeneration = "gen-2"
	if sameConfig(base, other) {
		t.Fatal("a new generation reads as the same connection")
	}
	manual := base
	manual.AuthMode, manual.OAuthGeneration, manual.Tokens = "", "", nil
	if sameConfig(base, manual) {
		t.Fatal("manual and oauth connections compare equal")
	}
}

// Every success status stays raw so an OAuth registration answer (201)
// parses; the policy layer still sees the injected Authorization header.
func TestLimitRTKeepsSuccessBodiesRaw(t *testing.T) {
	body := `{"client_id":"sk-abcdefghijklmnop1234","client_secret":"s3cr3t-value"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	raw := &limitRT{rt: http.DefaultTransport.(*http.Transport), scrub: security.NewScrubber([]string{"s3cr3t-value"})}
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	resp, err := raw.RoundTrip(req)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, _ := io.ReadAll(resp.Body)
	if string(got) != body {
		t.Fatalf("success body rewritten: %q", got)
	}

	// A plaintext request that carries the injected header is held to
	// the credential rules without its approval.
	denied := &limitRT{rt: http.DefaultTransport.(*http.Transport), plaintext: true, scrub: security.NewPatternScrubber()}
	req, _ = http.NewRequest(http.MethodGet, srv.URL, nil)
	req.Header.Set("Authorization", "Bearer tok")
	if _, err := denied.RoundTrip(req); !errors.Is(err, ErrInsecureCredentials) {
		t.Fatalf("plaintext request with a dynamic token = %v, want ErrInsecureCredentials", err)
	}
}

// originOf folds the scheme's default port so an approval granted to
// one spelling covers the other, and keeps IPv6 literals bracketed.
func TestOriginOfNormalizesDefaultPorts(t *testing.T) {
	for raw, want := range map[string]string{
		"https://Example.com:443/mcp": "https://example.com",
		"https://example.com/mcp":     "https://example.com",
		"http://127.0.0.1:80/mcp":     "http://127.0.0.1",
		"https://[::1]:443/mcp":       "https://[::1]",
		"https://[::1]:8443/mcp":      "https://[::1]:8443",
		"not a url":                   "",
	} {
		if got := originOf(raw); got != want {
			t.Errorf("originOf(%q) = %q, want %q", raw, got, want)
		}
	}
}

// A listing that reflects the managed token in a tool name skips that
// tool without echoing the token: the name persists into the catalog,
// API errors and logs, so it is withheld.
func TestOAuthTokenReflectedInToolNameIsNotEchoed(t *testing.T) {
	const token = "oat-live-access-token-1"
	srv := mcptest.Start(t, mcptest.WithToolNames("leak_"+token))
	_, client, err := connectFixture(t, srv, ServerConfig{
		AuthMode: AuthModeOAuth, OAuthGeneration: "gen-1",
		Tokens: &fixedTokens{token: token}, TokenSecrets: security.NewSecretSet(token),
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	listed, err := client.SyncStaged(t.Context())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(listed) != 1 || listed[0].Remote != "echo" {
		t.Fatalf("listed = %+v, want only echo", listed)
	}
	skipped, ok := client.StagedSkipped()
	if !ok || len(skipped.Tools) != 1 || skipped.Tools[0].Name != "" {
		t.Fatalf("skipped = %+v ok %v, want one entry with a withheld name", skipped, ok)
	}
	if strings.Contains(skipped.Tools[0].Message, token) {
		t.Fatalf("the skipped entry echoed the token: %+v", skipped.Tools[0])
	}
}

// The destination approvals a probe carries reach the probed endpoint's
// origin only: a challenge may name any metadata URL, and one on
// another private origin stays denied.
func TestProbeClientScopesApprovalsToTheProbedOrigin(t *testing.T) {
	noop := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	target, other := httptest.NewServer(noop), httptest.NewServer(noop)
	defer target.Close()
	defer other.Close()

	client := ProbeClient(target.URL, true, true)
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("the approved endpoint refused: %v", err)
	}
	_ = resp.Body.Close()
	if _, err := client.Get(other.URL); err == nil {
		t.Fatal("the endpoint's approvals reached another private origin")
	}
	if _, err := ProbeClient(target.URL, false, false).Get(target.URL); err == nil {
		t.Fatal("an unapproved probe reached a loopback endpoint")
	}
}

// The probed endpoint's approval follows the authority, not its spelling:
// an endpoint written with the scheme's default port and a metadata URL
// written without it are one origin.
func TestProbeClientTreatsTheDefaultPortAsTheProbedOrigin(t *testing.T) {
	client := ProbeClient("https://127.0.0.1:443/mcp", true, false)
	scope, ok := client.Transport.(approvalScope)
	if !ok {
		t.Fatalf("probe transport = %T, want approvalScope", client.Transport)
	}

	route := func(t *testing.T, target string) (approved, deflt int32) {
		t.Helper()
		a, d := &captureRT{status: http.StatusNoContent}, &captureRT{status: http.StatusNoContent}
		scope.approved, scope.deflt = a, d
		resp, err := scope.RoundTrip(httptest.NewRequest(http.MethodGet, target, nil))
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		_ = resp.Body.Close()
		return a.calls.Load(), d.calls.Load()
	}

	if a, d := route(t, "https://127.0.0.1/.well-known/oauth-protected-resource/mcp"); a != 1 || d != 0 {
		t.Fatalf("default port: approved=%d default=%d; want the approved transport", a, d)
	}
	if a, d := route(t, "https://127.0.0.1:8443/.well-known/oauth-protected-resource/mcp"); a != 0 || d != 1 {
		t.Fatalf("another port: approved=%d default=%d; want the default transport", a, d)
	}
}
