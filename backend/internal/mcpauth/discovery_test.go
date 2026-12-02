package mcpauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radch-ai/ava/backend/internal/mcptest"
	"github.com/radch-ai/ava/backend/internal/oauthtest"
)

// newDiscoverServer starts a server and registers routes on it.
func newDiscoverServer(t *testing.T, routes func(srv *httptest.Server)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.NewServeMux())
	t.Cleanup(srv.Close)
	routes(srv)
	return srv
}

// startResourceFixture serves an MCP endpoint behind a Bearer challenge
// whose advertised metadata document is built by docJSON from the fixture
// URL. It is the smallest server that exercises the strict advertised-URL
// path of discovery.
func startResourceFixture(t *testing.T, tls bool, docJSON func(srvURL string) string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var srv *httptest.Server
	if tls {
		srv = httptest.NewTLSServer(mux)
	} else {
		srv = httptest.NewServer(mux)
	}
	t.Cleanup(srv.Close)
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/prm"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/prm", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(docJSON(srv.URL)))
	})
	return srv
}

// assertCode fails unless err carries exactly the wanted protocol code.
func assertCode(t *testing.T, err error, want string) {
	t.Helper()
	var pe *ProtocolError
	if !errors.As(err, &pe) {
		t.Fatalf("error = %v (%T), want *ProtocolError %s", err, err, want)
	}
	if pe.Code != want {
		t.Fatalf("error code = %q, want %q", pe.Code, want)
	}
}

func TestDiscoverUsesAdvertisedMetadataFirst(t *testing.T) {
	var wellKnownHits atomic.Int32
	srv := newDiscoverServer(t, func(srv *httptest.Server) {
		mux := srv.Config.Handler.(*http.ServeMux)
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/prm"`)
			w.WriteHeader(http.StatusUnauthorized)
		})
		mux.HandleFunc("/prm", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"` + srv.URL + `/mcp","authorization_servers":["https://auth.example.com"]}`))
		})
		mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
			wellKnownHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		})
	})

	got, err := Discover(context.Background(), srv.URL+"/mcp", srv.Client())
	if err != nil || got == nil || !*got {
		t.Fatalf("Discover = %v, %v; want true", got, err)
	}
	if wellKnownHits.Load() != 0 {
		t.Fatalf("well-known probed despite advertised metadata")
	}
}

func TestDiscoverFallsBackToWellKnownInOrder(t *testing.T) {
	var order []string
	srv := newDiscoverServer(t, func(srv *httptest.Server) {
		mux := srv.Config.Handler.(*http.ServeMux)
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
		mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
			order = append(order, "path")
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
			order = append(order, "root")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"` + srv.URL + `/mcp","authorization_servers":["https://auth.example.com"]}`))
		})
	})

	got, err := Discover(context.Background(), srv.URL+"/mcp", srv.Client())
	if err != nil || got == nil || !*got {
		t.Fatalf("Discover = %v, %v; want true", got, err)
	}
	if len(order) != 2 || order[0] != "path" || order[1] != "root" {
		t.Fatalf("probe order = %v, want [path root]", order)
	}
}

func TestDiscoverBareUnauthorizedIsUnknown(t *testing.T) {
	srv := newDiscoverServer(t, func(srv *httptest.Server) {
		mux := srv.Config.Handler.(*http.ServeMux)
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
	})
	got, err := Discover(context.Background(), srv.URL+"/mcp", srv.Client())
	if got != nil {
		t.Fatalf("Discover = %v, want nil (unknown)", *got)
	}
	if err == nil {
		t.Fatal("Discover error = nil, want inconclusive")
	}
}

func TestDiscoverRejectsInvalidMetadata(t *testing.T) {
	for name, template := range map[string]string{
		"not json":               `not json`,
		"resource mismatch":      `{"resource":"https://elsewhere.example/mcp","authorization_servers":["https://auth.example.com"]}`,
		"missing resource":       `{"authorization_servers":["https://auth.example.com"]}`,
		"no authorization":       `{"resource":"$SRV/mcp","authorization_servers":[]}`,
		"insecure authorization": `{"resource":"$SRV/mcp","authorization_servers":["http://auth.example.com"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			var srvURL string
			srv := newDiscoverServer(t, func(srv *httptest.Server) {
				srvURL = srv.URL
				mux := srv.Config.Handler.(*http.ServeMux)
				mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusUnauthorized)
				})
				mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusNotFound)
				})
				mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(strings.ReplaceAll(template, "$SRV", srvURL)))
				})
			})
			if got, err := Discover(context.Background(), srv.URL+"/mcp", srv.Client()); got != nil || err == nil {
				t.Fatalf("Discover = %v, %v; want unknown", got, err)
			}
		})
	}
}

func TestDiscoverAdvertisedURLDedupedAgainstWellKnown(t *testing.T) {
	var rootHits atomic.Int32
	srv := newDiscoverServer(t, func(srv *httptest.Server) {
		mux := srv.Config.Handler.(*http.ServeMux)
		root := srv.URL + "/.well-known/oauth-protected-resource"
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+root+`"`)
			w.WriteHeader(http.StatusUnauthorized)
		})
		mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
			rootHits.Add(1)
			_, _ = w.Write([]byte(`{"resource":"` + srv.URL + `/mcp","authorization_servers":["https://auth.example.com"]}`))
		})
	})
	got, err := Discover(context.Background(), srv.URL+"/mcp", srv.Client())
	if err != nil || got == nil || !*got {
		t.Fatalf("Discover = %v, %v; want true", got, err)
	}
	if rootHits.Load() != 1 {
		t.Fatalf("root metadata fetched %d times, want 1", rootHits.Load())
	}
}

func TestDiscoverHonorsContextDeadline(t *testing.T) {
	srv := newDiscoverServer(t, func(srv *httptest.Server) {
		mux := srv.Config.Handler.(*http.ServeMux)
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(200 * time.Millisecond)
			w.WriteHeader(http.StatusUnauthorized)
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if got, err := Discover(ctx, srv.URL+"/mcp", srv.Client()); got != nil || err == nil {
		t.Fatalf("Discover = %v, %v; want unknown on deadline", got, err)
	}
}

func TestResourceMetadataURLParsing(t *testing.T) {
	for name, tc := range map[string]struct{ header, want string }{
		"quoted":              {`Bearer resource_metadata="https://x.example/prm"`, "https://x.example/prm"},
		"unquoted":            {`Bearer resource_metadata=https://x.example/prm`, "https://x.example/prm"},
		"second challenge":    {`Basic realm="a,b", Bearer resource_metadata="https://x.example/a,b"`, "https://x.example/a,b"},
		"escaped quote":       {`Bearer resource_metadata="https://x.example/a\"b"`, `https://x.example/a"b`},
		"quoted-pair slash":   {`Bearer resource_metadata="https://x.example\/prm"`, "https://x.example/prm"},
		"unterminated quote":  {`Bearer resource_metadata="https://x.example/prm`, ""},
		"absent":              {`Basic realm="x"`, ""},
		"wrong scheme":        {`Basic resource_metadata="https://x.example/prm"`, ""},
		"lowercase scheme":    {`bearer resource_metadata="https://x.example/prm"`, "https://x.example/prm"},
		"multiple parameters": {`Bearer realm="x", resource_metadata="https://x.example/prm"`, "https://x.example/prm"},
		"empty":               {``, ""},
		"case-insensitive":    {`Bearer Resource_Metadata="https://x.example/prm"`, "https://x.example/prm"},
	} {
		if got := bearerChallengeParams(tc.header)["resource_metadata"]; got != tc.want {
			t.Errorf("%s: bearerChallengeParams(%q)[resource_metadata] = %q, want %q", name, tc.header, got, tc.want)
		}
	}
}

func TestDiscoverResourceReturnsDocumentFacts(t *testing.T) {
	srv := startResourceFixture(t, false, func(u string) string {
		return `{"resource":"` + u + `/mcp","authorization_servers":["https://auth.one.example","https://auth.two.example"],"scopes_supported":["openid","email"]}`
	})
	info, err := DiscoverResource(context.Background(), srv.URL+"/mcp", nil)
	if err != nil {
		t.Fatalf("DiscoverResource error = %v", err)
	}
	if info == nil {
		t.Fatal("DiscoverResource = nil, want result")
	}
	if info.Resource != srv.URL+"/mcp" {
		t.Fatalf("resource = %q, want %q", info.Resource, srv.URL+"/mcp")
	}
	if len(info.AuthorizationServers) != 2 || info.AuthorizationServers[0] != "https://auth.one.example" || info.AuthorizationServers[1] != "https://auth.two.example" {
		t.Fatalf("authorization_servers = %v", info.AuthorizationServers)
	}
	if sc := info.Scopes(); len(sc) != 2 || sc[0] != "openid" || sc[1] != "email" {
		t.Fatalf("Scopes() = %v, want document scopes", sc)
	}
	if len(info.ChallengeScopes) != 0 {
		t.Fatalf("challenge scopes = %v, want none", info.ChallengeScopes)
	}
}

func TestDiscoverResourceChallengeScopesWin(t *testing.T) {
	srv := newDiscoverServer(t, func(srv *httptest.Server) {
		mux := srv.Config.Handler.(*http.ServeMux)
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/prm", scope="mcp:tools mcp:servers"`)
			w.WriteHeader(http.StatusUnauthorized)
		})
		mux.HandleFunc("/prm", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"` + srv.URL + `/mcp","authorization_servers":["https://auth.example.com"],"scopes_supported":["openid"]}`))
		})
	})
	info, err := DiscoverResource(context.Background(), srv.URL+"/mcp", srv.Client())
	if err != nil {
		t.Fatalf("DiscoverResource error = %v", err)
	}
	if sc := info.Scopes(); len(sc) != 2 || sc[0] != "mcp:tools" || sc[1] != "mcp:servers" {
		t.Fatalf("Scopes() = %v, want challenge scopes", sc)
	}
	if len(info.ScopesSupported) != 1 || info.ScopesSupported[0] != "openid" {
		t.Fatalf("scopes_supported = %v", info.ScopesSupported)
	}
}

func TestDiscoverResourceChallengeScopeWithoutMetadataURL(t *testing.T) {
	// A 401 may carry only a scope hint: the well-known document still
	// decides support, and the challenge scopes remain the live choice.
	srv := newDiscoverServer(t, func(srv *httptest.Server) {
		mux := srv.Config.Handler.(*http.ServeMux)
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer scope="mcp:tools"`)
			w.WriteHeader(http.StatusUnauthorized)
		})
		mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"` + srv.URL + `/mcp","authorization_servers":["https://auth.example.com"],"scopes_supported":["openid"]}`))
		})
	})
	info, err := DiscoverResource(context.Background(), srv.URL+"/mcp", srv.Client())
	if err != nil {
		t.Fatalf("DiscoverResource error = %v", err)
	}
	if sc := info.Scopes(); len(sc) != 1 || sc[0] != "mcp:tools" {
		t.Fatalf("Scopes() = %v, want challenge scopes", sc)
	}
}

func TestDiscoverResourceNoScopesAnywhere(t *testing.T) {
	srv := startResourceFixture(t, false, func(u string) string {
		return `{"resource":"` + u + `/mcp","authorization_servers":["https://auth.example.com"]}`
	})
	info, err := DiscoverResource(context.Background(), srv.URL+"/mcp", srv.Client())
	if err != nil {
		t.Fatalf("DiscoverResource error = %v", err)
	}
	if sc := info.Scopes(); sc != nil {
		t.Fatalf("Scopes() = %v, want nil", sc)
	}
}

func TestDiscoverResourceAdvertisedFailureHasNoFallback(t *testing.T) {
	for name, status := range map[string]int{
		"not found":    http.StatusNotFound,
		"server error": http.StatusInternalServerError,
	} {
		t.Run(name, func(t *testing.T) {
			var wellKnownHits atomic.Int32
			srv := newDiscoverServer(t, func(srv *httptest.Server) {
				mux := srv.Config.Handler.(*http.ServeMux)
				mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/prm"`)
					w.WriteHeader(http.StatusUnauthorized)
				})
				mux.HandleFunc("/prm", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(status)
				})
				mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
					wellKnownHits.Add(1)
					w.WriteHeader(http.StatusNotFound)
				})
				mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
					wellKnownHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"resource":"` + srv.URL + `/mcp","authorization_servers":["https://auth.example.com"]}`))
				})
			})
			info, err := DiscoverResource(context.Background(), srv.URL+"/mcp", srv.Client())
			if info != nil || err == nil {
				t.Fatalf("DiscoverResource = %v, %v; want error", info, err)
			}
			assertCode(t, err, CodeInvalidMetadata)
			if wellKnownHits.Load() != 0 {
				t.Fatalf("well-known probed %d times despite authoritative advertised URL", wellKnownHits.Load())
			}
		})
	}
}

func TestDiscoverResourceAdvertisedDowngradeRejected(t *testing.T) {
	// An HTTPS endpoint must not follow an advertised plain-HTTP metadata
	// URL; the rejection must not fall back to a well-known document that
	// would otherwise succeed.
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/downgrade", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+strings.Replace(srv.URL, "https://", "http://", 1)+`/prm"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	validDoc := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resource":"` + srv.URL + `/downgrade","authorization_servers":["https://auth.example.com"]}`))
	}
	mux.HandleFunc("/.well-known/oauth-protected-resource/downgrade", func(w http.ResponseWriter, _ *http.Request) {
		validDoc(w)
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
		validDoc(w)
	})
	info, err := DiscoverResource(context.Background(), srv.URL+"/downgrade", srv.Client())
	if info != nil || err == nil {
		t.Fatalf("DiscoverResource = %v, %v; want error", info, err)
	}
	assertCode(t, err, CodeInvalidMetadata)
}

func TestDiscoverResourceWellKnownNon404Aborts(t *testing.T) {
	var rootHits atomic.Int32
	srv := newDiscoverServer(t, func(srv *httptest.Server) {
		mux := srv.Config.Handler.(*http.ServeMux)
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
		mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		})
		mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, _ *http.Request) {
			rootHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		})
	})
	info, err := DiscoverResource(context.Background(), srv.URL+"/mcp", srv.Client())
	if info != nil || err == nil {
		t.Fatalf("DiscoverResource = %v, %v; want error", info, err)
	}
	assertCode(t, err, CodeInvalidMetadata)
	if rootHits.Load() != 0 {
		t.Fatalf("root well-known probed after non-404 path candidate")
	}
}

func TestDiscoverResourceAllWellKnownMissing(t *testing.T) {
	srv := newDiscoverServer(t, func(srv *httptest.Server) {
		mux := srv.Config.Handler.(*http.ServeMux)
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
	})
	info, err := DiscoverResource(context.Background(), srv.URL+"/mcp", srv.Client())
	if info != nil || err == nil {
		t.Fatalf("DiscoverResource = %v, %v; want error", info, err)
	}
	var pe *ProtocolError
	if !errors.As(err, &pe) || pe.StatusCode != http.StatusNotFound {
		t.Fatalf("error = %v, want 404 protocol error", err)
	}
}

func TestDiscoverResourceFragmentInAuthorizationServerRejected(t *testing.T) {
	for name, issuer := range map[string]string{
		"fragment": "https://auth.example.com/#frag",
		"query":    "https://auth.example.com/?q=1",
		"userinfo": "https://user:pw@auth.example.com",
	} {
		t.Run(name, func(t *testing.T) {
			srv := startResourceFixture(t, false, func(u string) string {
				return `{"resource":"` + u + `/mcp","authorization_servers":["` + issuer + `"]}`
			})
			if info, err := DiscoverResource(context.Background(), srv.URL+"/mcp", srv.Client()); info != nil || err == nil {
				t.Fatalf("DiscoverResource = %v, %v; want error", info, err)
			}
		})
	}
}

func TestDiscoverResourceAdvertisedURLValidation(t *testing.T) {
	for name, advertised := range map[string]string{
		"userinfo": "https://user:pw@127.0.0.1/prm",
		"fragment": "https://127.0.0.1/prm#frag",
	} {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			srv := httptest.NewTLSServer(mux)
			t.Cleanup(srv.Close)
			mux.HandleFunc("/mcp", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+advertised+`"`)
				w.WriteHeader(http.StatusUnauthorized)
			})
			if info, err := DiscoverResource(context.Background(), srv.URL+"/mcp", srv.Client()); info != nil || err == nil {
				t.Fatalf("DiscoverResource = %v, %v; want error", info, err)
			}
		})
	}
}

func TestDiscoverResourceAssociation(t *testing.T) {
	for name, tc := range map[string]struct {
		resource string
		wantErr  bool
	}{
		"exact":                      {"$SRV/mcp", false},
		"trailing slash on resource": {"$SRV/mcp/", false},
		"path case differs":          {"$SRV/Mcp", true},
		"path differs":               {"$SRV/mcp/other", true},
		"different host":             {"https://elsewhere.example/mcp", true},
		"fragment":                   {"$SRV/mcp#frag", true},
		"query":                      {"$SRV/mcp?x=1", true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := startResourceFixture(t, false, func(u string) string {
				return `{"resource":"` + strings.ReplaceAll(tc.resource, "$SRV", u) + `","authorization_servers":["https://auth.example.com"]}`
			})
			info, err := DiscoverResource(context.Background(), srv.URL+"/mcp", srv.Client())
			if tc.wantErr {
				if info != nil || err == nil {
					t.Fatalf("DiscoverResource = %v, %v; want error", info, err)
				}
				assertCode(t, err, CodeInvalidMetadata)
				return
			}
			if err != nil {
				t.Fatalf("DiscoverResource error = %v", err)
			}
		})
	}
}

func TestSameResourceAssociation(t *testing.T) {
	for name, tc := range map[string]struct {
		resource string
		endpoint string
		want     bool
	}{
		"identical":               {"https://example.com/mcp", "https://example.com/mcp", true},
		"trailing slash resource": {"https://example.com/mcp/", "https://example.com/mcp", true},
		"trailing slash endpoint": {"https://example.com/mcp", "https://example.com/mcp/", true},
		"both trailing slashes":   {"https://example.com/mcp/", "https://example.com/mcp/", true},
		"host case-insensitive":   {"https://EXAMPLE.com/mcp", "https://example.com/mcp", true},
		"scheme mismatch":         {"http://example.com/mcp", "https://example.com/mcp", false},
		"scheme case-insensitive": {"HTTPS://example.com/mcp", "https://example.com/mcp", true},
		"path case-sensitive":     {"https://example.com/Mcp", "https://example.com/mcp", false},
		"path prefix":             {"https://example.com/mcp/sub", "https://example.com/mcp", false},
		"different host":          {"https://other.example/mcp", "https://example.com/mcp", false},
		"different port":          {"https://example.com:8443/mcp", "https://example.com/mcp", false},
		"resource not a url":      {"example.com/mcp", "https://example.com/mcp", false},
		"fragment":                {"https://example.com/mcp#frag", "https://example.com/mcp", false},
		"query":                   {"https://example.com/mcp?x=1", "https://example.com/mcp", false},
		"empty query delimiter":   {"https://example.com/mcp?", "https://example.com/mcp", false},
		"userinfo":                {"https://user:pw@example.com/mcp", "https://example.com/mcp", false},
	} {
		ep, err := url.Parse(tc.endpoint)
		if err != nil {
			t.Fatalf("%s: bad endpoint: %v", name, err)
		}
		if got := sameResource(tc.resource, ep); got != tc.want {
			t.Errorf("%s: sameResource(%q, %q) = %v, want %v", name, tc.resource, tc.endpoint, got, tc.want)
		}
	}
}

func TestDiscoverResourceAgainstProtectedMCPFixture(t *testing.T) {
	as := oauthtest.Start(t)
	mcp := mcptest.Start(t, mcptest.WithOAuth(as.URL, as.IsValidAccessToken))
	ctx := context.Background()

	// Unauthenticated discovery: the MCP fixture's challenge points at its
	// own protected-resource document, which names the authorization
	// server fixture.
	info, err := DiscoverResource(ctx, mcp.URL, &http.Client{})
	if err != nil {
		t.Fatalf("DiscoverResource error = %v", err)
	}
	if info.Resource != mcp.URL {
		t.Fatalf("resource = %q, want %q", info.Resource, mcp.URL)
	}
	if len(info.AuthorizationServers) != 1 || info.AuthorizationServers[0] != as.URL {
		t.Fatalf("authorization_servers = %v, want [%s]", info.AuthorizationServers, as.URL)
	}
	if sc := info.Scopes(); len(sc) != 1 || sc[0] != "mcp:tools" {
		t.Fatalf("Scopes() = %v, want [mcp:tools]", sc)
	}

	// A real grant on the authorization server yields a token the
	// protected MCP endpoint accepts.
	md, err := FetchServerMetadata(ctx, as.URL, as.Client())
	if err != nil {
		t.Fatalf("FetchServerMetadata error = %v", err)
	}
	const callback = "https://ava.example/api/mcp/oauth/callback"
	client, err := RegisterClient(ctx, md, callback, "web", as.Client())
	if err != nil {
		t.Fatalf("RegisterClient error = %v", err)
	}
	state, err := NewState()
	if err != nil {
		t.Fatalf("NewState error = %v", err)
	}
	verifier := "fixture-verifier-0123456789012345678901234567890123456789"
	authorizeURL := AuthorizeURL(md, client.ClientID, callback, state, verifier, mcp.URL, info.Scopes())
	loc, err := url.Parse(as.Consent(t, authorizeURL))
	if err != nil {
		t.Fatalf("consent redirect: %v", err)
	}
	grant, err := ExchangeCode(ctx, md, client, loc.Query().Get("code"), verifier, callback, mcp.URL, as.Client())
	if err != nil {
		t.Fatalf("ExchangeCode error = %v", err)
	}
	if !as.IsValidAccessToken(grant.AccessToken) {
		t.Fatal("issued access token is not valid on the fixture")
	}

	probe := func(token string) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, mcp.URL, strings.NewReader(initializeProbe))
		if err != nil {
			t.Fatalf("probe request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := (&http.Client{}).Do(req)
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = resp.Body.Read(make([]byte, 1))
		return resp.StatusCode
	}
	if code := probe(grant.AccessToken); code == http.StatusUnauthorized {
		t.Fatal("valid token still challenged by the MCP fixture")
	}
	if code := probe("not-a-token"); code != http.StatusUnauthorized {
		t.Fatalf("invalid token status = %d, want 401", code)
	}
}
