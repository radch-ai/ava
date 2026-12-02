package mcpauth

// Authorization-server metadata: candidate order, exact issuer binding,
// endpoint/PKCE validation, and auth-method support. The flow tests use
// the oauthtest authorization-server fixture; candidate-order and
// failure-status cases use plain TLS test servers so each route is
// observable.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/radch-ai/ava/backend/internal/oauthtest"
)

// fixedMetadata is a complete RFC 8414 document for issuer.
func fixedMetadata(issuer string) map[string]any {
	return map[string]any{
		"issuer":                                         issuer,
		"authorization_endpoint":                         issuer + "/authorize",
		"token_endpoint":                                 issuer + "/token",
		"registration_endpoint":                          issuer + "/register",
		"code_challenge_methods_supported":               []any{"S256"},
		"token_endpoint_auth_methods_supported":          []any{"none", "client_secret_basic", "client_secret_post"},
		"scopes_supported":                               []any{"openid", "mcp:tools"},
		"authorization_response_iss_parameter_supported": true,
		"client_id_metadata_document_supported":          true,
	}
}

// writeJSONDoc renders one metadata document as a JSON response.
func writeJSONDoc(t *testing.T, w http.ResponseWriter, doc map[string]any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		t.Fatalf("encode metadata: %v", err)
	}
}

func TestFetchServerMetadataFromFixture(t *testing.T) {
	as := oauthtest.Start(t)
	md, err := FetchServerMetadata(context.Background(), as.URL, as.Client())
	if err != nil {
		t.Fatalf("FetchServerMetadata error = %v", err)
	}
	if md.Issuer != as.URL {
		t.Fatalf("issuer = %q, want %q", md.Issuer, as.URL)
	}
	if md.AuthorizationEndpoint != as.URL+"/authorize" {
		t.Fatalf("authorization_endpoint = %q", md.AuthorizationEndpoint)
	}
	if md.TokenEndpoint != as.URL+"/token" {
		t.Fatalf("token_endpoint = %q", md.TokenEndpoint)
	}
	if md.RegistrationEndpoint != as.URL+"/register" {
		t.Fatalf("registration_endpoint = %q", md.RegistrationEndpoint)
	}
	if !md.AuthorizationResponseISSParameterSupported {
		t.Fatal("authorization_response_iss_parameter_supported = false, want true")
	}
	if !md.ClientIDMetadataDocumentSupported {
		t.Fatal("client_id_metadata_document_supported = false, want true")
	}
	hasS256 := false
	for _, m := range md.CodeChallengeMethodsSupported {
		if m == "S256" {
			hasS256 = true
		}
	}
	if !hasS256 {
		t.Fatalf("code_challenge_methods_supported = %v, want S256", md.CodeChallengeMethodsSupported)
	}
	for _, method := range []string{"none", "client_secret_basic", "client_secret_post"} {
		if !md.SupportsAuthMethod(method) {
			t.Fatalf("SupportsAuthMethod(%q) = false, want true", method)
		}
	}
	if md.SupportsAuthMethod("client_secret_jwt") {
		t.Fatal("SupportsAuthMethod(client_secret_jwt) = true, want false")
	}
}

func TestFetchServerMetadataIssuerPath(t *testing.T) {
	as := oauthtest.Start(t, oauthtest.WithIssuerPath("/tenant"))
	md, err := FetchServerMetadata(context.Background(), as.URL, as.Client())
	if err != nil {
		t.Fatalf("FetchServerMetadata error = %v", err)
	}
	if md.Issuer != as.URL {
		t.Fatalf("issuer = %q, want %q", md.Issuer, as.URL)
	}
	if md.TokenEndpoint != as.URL+"/token" {
		t.Fatalf("token_endpoint = %q", md.TokenEndpoint)
	}
}

func TestFetchServerMetadataOIDCDiscoveryOnly(t *testing.T) {
	as := oauthtest.Start(t, oauthtest.WithOIDCDiscoveryOnly())
	md, err := FetchServerMetadata(context.Background(), as.URL, as.Client())
	if err != nil {
		t.Fatalf("FetchServerMetadata error = %v", err)
	}
	if md.AuthorizationEndpoint == "" || md.TokenEndpoint == "" {
		t.Fatalf("endpoints missing after OIDC fallback: %+v", md)
	}
}

func TestFetchServerMetadataCandidateOrder(t *testing.T) {
	t.Run("oauth before oidc", func(t *testing.T) {
		var oauthHits, oidcHits atomic.Int32
		mux := http.NewServeMux()
		srv := httptest.NewTLSServer(mux)
		t.Cleanup(srv.Close)
		issuer := srv.URL + "/tenant"
		mux.HandleFunc("/.well-known/oauth-authorization-server/tenant", func(w http.ResponseWriter, _ *http.Request) {
			oauthHits.Add(1)
			writeJSONDoc(t, w, fixedMetadata(issuer))
		})
		mux.HandleFunc("/.well-known/openid-configuration/tenant", func(w http.ResponseWriter, _ *http.Request) {
			oidcHits.Add(1)
			writeJSONDoc(t, w, fixedMetadata(issuer))
		})
		if _, err := FetchServerMetadata(context.Background(), issuer, srv.Client()); err != nil {
			t.Fatalf("FetchServerMetadata error = %v", err)
		}
		if oauthHits.Load() != 1 || oidcHits.Load() != 0 {
			t.Fatalf("hits oauth=%d oidc=%d, want 1/0", oauthHits.Load(), oidcHits.Load())
		}
	})
	t.Run("oidc path before tenant discovery", func(t *testing.T) {
		var oidcHits, tenantHits atomic.Int32
		mux := http.NewServeMux()
		srv := httptest.NewTLSServer(mux)
		t.Cleanup(srv.Close)
		issuer := srv.URL + "/tenant"
		mux.HandleFunc("/.well-known/oauth-authorization-server/tenant", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/.well-known/openid-configuration/tenant", func(w http.ResponseWriter, _ *http.Request) {
			oidcHits.Add(1)
			writeJSONDoc(t, w, fixedMetadata(issuer))
		})
		mux.HandleFunc("/tenant/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
			tenantHits.Add(1)
			writeJSONDoc(t, w, fixedMetadata(issuer))
		})
		if _, err := FetchServerMetadata(context.Background(), issuer, srv.Client()); err != nil {
			t.Fatalf("FetchServerMetadata error = %v", err)
		}
		if oidcHits.Load() != 1 || tenantHits.Load() != 0 {
			t.Fatalf("hits oidc=%d tenant=%d, want 1/0", oidcHits.Load(), tenantHits.Load())
		}
	})
	t.Run("tenant discovery last", func(t *testing.T) {
		var tenantHits atomic.Int32
		mux := http.NewServeMux()
		srv := httptest.NewTLSServer(mux)
		t.Cleanup(srv.Close)
		issuer := srv.URL + "/tenant"
		mux.HandleFunc("/.well-known/oauth-authorization-server/tenant", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/.well-known/openid-configuration/tenant", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/tenant/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
			tenantHits.Add(1)
			writeJSONDoc(t, w, fixedMetadata(issuer))
		})
		if _, err := FetchServerMetadata(context.Background(), issuer, srv.Client()); err != nil {
			t.Fatalf("FetchServerMetadata error = %v", err)
		}
		if tenantHits.Load() != 1 {
			t.Fatalf("tenant discovery hits = %d, want 1", tenantHits.Load())
		}
	})
	t.Run("root issuer oauth before oidc", func(t *testing.T) {
		var oauthHits, oidcHits atomic.Int32
		mux := http.NewServeMux()
		srv := httptest.NewTLSServer(mux)
		t.Cleanup(srv.Close)
		mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
			oauthHits.Add(1)
			writeJSONDoc(t, w, fixedMetadata(srv.URL))
		})
		mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
			oidcHits.Add(1)
			writeJSONDoc(t, w, fixedMetadata(srv.URL))
		})
		if _, err := FetchServerMetadata(context.Background(), srv.URL, srv.Client()); err != nil {
			t.Fatalf("FetchServerMetadata error = %v", err)
		}
		if oauthHits.Load() != 1 || oidcHits.Load() != 0 {
			t.Fatalf("hits oauth=%d oidc=%d, want 1/0", oauthHits.Load(), oidcHits.Load())
		}
	})
}

func TestFetchServerMetadataNon404Aborts(t *testing.T) {
	var oidcHits atomic.Int32
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	issuer := srv.URL + "/tenant"
	mux.HandleFunc("/.well-known/oauth-authorization-server/tenant", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/.well-known/openid-configuration/tenant", func(w http.ResponseWriter, _ *http.Request) {
		oidcHits.Add(1)
		writeJSONDoc(t, w, fixedMetadata(issuer))
	})
	_, err := FetchServerMetadata(context.Background(), issuer, srv.Client())
	if err == nil {
		t.Fatal("FetchServerMetadata error = nil, want failure")
	}
	assertCode(t, err, CodeInvalidMetadata)
	if oidcHits.Load() != 0 {
		t.Fatalf("oidc candidate probed %d times after non-404 first candidate", oidcHits.Load())
	}
}

func TestFetchServerMetadataIssuerMismatch(t *testing.T) {
	as := oauthtest.Start(t, oauthtest.WithMetadataVariant(func(doc map[string]any) {
		doc["issuer"] = "https://other.example"
	}))
	_, err := FetchServerMetadata(context.Background(), as.URL, as.Client())
	if err == nil {
		t.Fatal("FetchServerMetadata error = nil, want issuer mismatch")
	}
	assertCode(t, err, CodeIssuerMismatch)
}

func TestFetchServerMetadataPKCEUnsupported(t *testing.T) {
	for name, mutate := range map[string]func(doc map[string]any){
		"methods absent": func(doc map[string]any) { delete(doc, "code_challenge_methods_supported") },
		"plain only":     func(doc map[string]any) { doc["code_challenge_methods_supported"] = []any{"plain"} },
	} {
		t.Run(name, func(t *testing.T) {
			as := oauthtest.Start(t, oauthtest.WithMetadataVariant(mutate))
			_, err := FetchServerMetadata(context.Background(), as.URL, as.Client())
			if err == nil {
				t.Fatal("FetchServerMetadata error = nil, want pkce_unsupported")
			}
			assertCode(t, err, CodePKCEUnsupported)
		})
	}
}

func TestFetchServerMetadataEndpointValidation(t *testing.T) {
	for name, mutate := range map[string]func(doc map[string]any){
		"authorization endpoint missing":  func(doc map[string]any) { delete(doc, "authorization_endpoint") },
		"token endpoint missing":          func(doc map[string]any) { delete(doc, "token_endpoint") },
		"authorization endpoint insecure": func(doc map[string]any) { doc["authorization_endpoint"] = "http://auth.example/authorize" },
		"token endpoint insecure":         func(doc map[string]any) { doc["token_endpoint"] = "http://auth.example/token" },
		"registration endpoint insecure":  func(doc map[string]any) { doc["registration_endpoint"] = "http://auth.example/register" },
		"authorization endpoint fragment": func(doc map[string]any) { doc["authorization_endpoint"] = "https://auth.example/authorize#frag" },
		"token endpoint fragment":         func(doc map[string]any) { doc["token_endpoint"] = "https://auth.example/token#frag" },
		"registration endpoint userinfo":  func(doc map[string]any) { doc["registration_endpoint"] = "https://user:pw@auth.example/register" },
		"document not json":               func(doc map[string]any) { doc["issuer"] = 42 },
	} {
		t.Run(name, func(t *testing.T) {
			as := oauthtest.Start(t, oauthtest.WithMetadataVariant(mutate))
			_, err := FetchServerMetadata(context.Background(), as.URL, as.Client())
			if err == nil {
				t.Fatal("FetchServerMetadata error = nil, want invalid_metadata")
			}
			assertCode(t, err, CodeInvalidMetadata)
		})
	}
}

func TestFetchServerMetadataRejectsBadIssuerInput(t *testing.T) {
	for name, issuer := range map[string]string{
		"plain http": "http://auth.example",
		"no scheme":  "auth.example",
		"fragment":   "https://auth.example/#frag",
		"query":      "https://auth.example/?q=1",
		"user info":  "https://user:pw@auth.example",
		"not a url":  "https://auth exam ple",
		"empty":      "",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := FetchServerMetadata(context.Background(), issuer, nil)
			if err == nil {
				t.Fatal("FetchServerMetadata error = nil, want invalid_request")
			}
			assertCode(t, err, CodeInvalidRequest)
		})
	}
}

func TestSupportsAuthMethodAbsentList(t *testing.T) {
	md := &ServerMetadata{Issuer: "https://auth.example"}
	if !md.SupportsAuthMethod("client_secret_basic") {
		t.Fatal("absent list must imply client_secret_basic")
	}
	for _, m := range []string{"none", "client_secret_post", "client_secret_jwt"} {
		if md.SupportsAuthMethod(m) {
			t.Fatalf("SupportsAuthMethod(%q) = true, want false", m)
		}
	}
	empty := &ServerMetadata{Issuer: "https://auth.example", TokenEndpointAuthMethodsSupported: []string{}}
	if !empty.SupportsAuthMethod("client_secret_basic") {
		t.Fatal("empty list must imply client_secret_basic")
	}
}
