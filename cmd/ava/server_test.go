package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/auth"
	"github.com/radch-ai/ava/backend/sqlstore"
	"github.com/radch-ai/ava/gateway"
	"github.com/radch-ai/ava/ui/web"
	"github.com/radch-ai/ava/utils"
)

const chainToken = "chain-ui-token-0123456789"

// TestServerChain exercises the full wiring: utils.Serve's outer mux
// (healthz + delegation) on top of main's component mounts, auth
// included. Every endpoint is reached the way a real client would.
func TestServerChain(t *testing.T) {
	logger := zerolog.Nop()

	sqlDB, err := sqlstore.OpenSQLite(filepath.Join(t.TempDir(), "ava.db"))
	if err != nil {
		t.Fatalf("sqlstore.OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	apiRouter, authSessions, runSvc, err := backend.New(sqlDB, logger,
		bytes.Repeat([]byte{0x42}, 32), backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	t.Cleanup(runSvc.CloseTools)
	authMiddleware, err := auth.NewMiddleware(chainToken, authSessions)
	if err != nil {
		t.Fatalf("auth.NewMiddleware: %v", err)
	}
	apiHandler := authMiddleware.Authenticate(apiRouter, backend.OAuthCallbackRoute)

	wsHandler, err := gateway.New(&gateway.Config{
		Tools: runSvc.AgentTools,
	}, logger)
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}

	// Same mounts main builds: the API guarded by the auth middleware,
	// stamped to prove delegation, then the /api prefix stripped at the
	// mount; gateway at /ws.
	stampedAPI := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Chain", "api")
		apiHandler.ServeHTTP(w, r)
	})
	root := newRootMux(stampedAPI, wsHandler, nil)

	addr, stop := startServer(t, root)
	defer stop()

	// do runs one request, optionally carrying the session cookie.
	do := func(method, path, sessionID string) *http.Response {
		t.Helper()
		var body io.Reader
		if method == http.MethodPost && strings.HasSuffix(path, "/auth/exchange") {
			body = strings.NewReader(`{"token":"` + chainToken + `"}`)
		}
		req, _ := http.NewRequest(method, "http://"+addr+path, body)
		if sessionID != "" {
			req.AddCookie(&http.Cookie{Name: "ava_session", Value: sessionID})
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	check := func(method, path string, wantStatus int, sessionID string) {
		t.Helper()
		resp := do(method, path, sessionID)
		if resp.StatusCode != wantStatus {
			t.Errorf("%s %s status = %d, want %d", method, path, resp.StatusCode, wantStatus)
		}
	}

	// exchange returns the session cookie the response set, if any.
	exchange := func() string {
		t.Helper()
		for _, c := range do(http.MethodPost, "/api/auth/exchange", "").Cookies() {
			if c.Name == "ava_session" {
				return c.Value
			}
		}
		return ""
	}

	// Serve's own endpoint, and the mounts it delegates to.
	check(http.MethodGet, "/healthz", http.StatusOK, "")
	check(http.MethodPost, "/healthz", http.StatusMethodNotAllowed, "")
	check(http.MethodGet, "/ws", http.StatusUpgradeRequired, "")
	check(http.MethodGet, "/", http.StatusNotFound, "")

	// Unauthenticated, the guard owns everything under /api, except the
	// provider's return: that route arrives cross-site without the
	// Strict cookie and answers its own failure page.
	check(http.MethodGet, "/api/", http.StatusUnauthorized, "")
	check(http.MethodGet, "/api/agents", http.StatusUnauthorized, "")
	check(http.MethodGet, "/api/mcp/oauth/callback", http.StatusBadRequest, "")

	// Exchange mints a session through the whole chain, and the session
	// unlocks the backend — the stamp proves the request still reaches
	// the mounted handler.
	session := exchange()
	if session == "" {
		t.Fatal("exchange set no ava_session cookie")
	}
	check(http.MethodGet, "/api/auth/me", http.StatusOK, session)
	resp := do(http.MethodGet, "/api/agents", session)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("authed agents status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Chain"); got != "api" {
		t.Errorf("authed agents header X-Chain = %q, want %q", got, "api")
	}

	// OAuth sign-in needs no origin configuration: a correctly addressed
	// browser request reaches normal target validation, and an unknown
	// target answers 404.
	oauthReq, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/api/mcp/oauth/prepare",
		strings.NewReader(`{"serverId":"missing","returnTo":"/plugins/catalog"}`))
	oauthReq.AddCookie(&http.Cookie{Name: "ava_session", Value: session})
	oauthReq.Header.Set("Origin", "http://"+addr)
	oauthResp, err := http.DefaultClient.Do(oauthReq)
	if err != nil {
		t.Fatalf("oauth prepare: %v", err)
	}
	defer func() { _ = oauthResp.Body.Close() }()
	if oauthResp.StatusCode != http.StatusNotFound {
		t.Fatalf("oauth prepare = %d; want 404 for the unknown target, not a configuration error", oauthResp.StatusCode)
	}
}

// startServer runs h through utils.Serve on a free loopback port and returns
// the address; stop shuts the server down and reports a serve error.
func startServer(t *testing.T, h http.Handler) (addr string, stop func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr = ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- utils.Serve(ctx, h, addr, zerolog.Nop()) }()

	for range 100 {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			return addr, func() {
				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("Serve: %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Error("server did not shut down")
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	t.Fatalf("server never came up at %s", addr)
	return "", nil
}

// TestWebMode mounts what `ava web` serves: the web client owns every path
// the API and the gateway do not.
func TestWebMode(t *testing.T) {
	logger := zerolog.Nop()

	sqlDB, err := sqlstore.OpenSQLite(filepath.Join(t.TempDir(), "ava.db"))
	if err != nil {
		t.Fatalf("sqlstore.OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	apiRouter, authSessions, runSvc, err := backend.New(sqlDB, logger,
		bytes.Repeat([]byte{0x42}, 32), backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	t.Cleanup(runSvc.CloseTools)
	authMiddleware, err := auth.NewMiddleware(chainToken, authSessions)
	if err != nil {
		t.Fatalf("auth.NewMiddleware: %v", err)
	}
	wsHandler, err := gateway.New(&gateway.Config{Tools: runSvc.AgentTools}, logger)
	if err != nil {
		t.Fatalf("gateway.New: %v", err)
	}

	ui, err := web.NewHandler(fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>index</title>")},
		"200.html":   {Data: []byte("<!doctype html><title>fallback</title>")},
	})
	if err != nil {
		t.Fatalf("web.NewHandler: %v", err)
	}
	addr, stop := startServer(t,
		newRootMux(authMiddleware.Authenticate(apiRouter, backend.OAuthCallbackRoute), authMiddleware.Guard(wsHandler), ui))
	defer stop()

	cases := []struct {
		name   string
		path   string
		status int
		body   string
	}{
		{name: "healthz is served", path: "/healthz", status: http.StatusOK, body: "{\"status\":\"ok\"}\n"},
		{name: "homepage", path: "/", status: http.StatusOK, body: "<!doctype html><title>index</title>"},
		{name: "agent deep link falls back", path: "/agent/x", status: http.StatusOK, body: "<!doctype html><title>fallback</title>"},
		{name: "missing asset falls back", path: "/_app/immutable/missing.js", status: http.StatusOK, body: "<!doctype html><title>fallback</title>"},
		{name: "api stays guarded", path: "/api/agents", status: http.StatusUnauthorized},
		{name: "api without trailing slash stays guarded", path: "/api", status: http.StatusUnauthorized},
		{name: "gateway stays guarded", path: "/ws", status: http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Get("http://" + addr + tc.path)
			if err != nil {
				t.Fatalf("GET %s: %v", tc.path, err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != tc.status {
				t.Errorf("GET %s status = %d, want %d", tc.path, resp.StatusCode, tc.status)
			}
			if tc.body != "" && string(body) != tc.body {
				t.Errorf("GET %s body = %q, want %q", tc.path, body, tc.body)
			}
		})
	}
}
