package mcpauth

// Client setup: dynamic registration against the fixture, client-ID
// metadata documents, and supplied credentials. Method selection follows
// the advertised token_endpoint_auth_methods_supported list.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/internal/oauthtest"
)

const testCallbackURL = "https://ava.example/api/mcp/oauth/callback"

// fixtureMetadata fetches metadata from a running authorization-server
// fixture.
func fixtureMetadata(t *testing.T, as *oauthtest.Server) *ServerMetadata {
	t.Helper()
	md, err := FetchServerMetadata(context.Background(), as.URL, as.Client())
	if err != nil {
		t.Fatalf("FetchServerMetadata error = %v", err)
	}
	return md
}

func TestRegisterClientWithFixture(t *testing.T) {
	as := oauthtest.Start(t)
	md := fixtureMetadata(t, as)
	setup, err := RegisterClient(context.Background(), md, testCallbackURL, "web", as.Client())
	if err != nil {
		t.Fatalf("RegisterClient error = %v", err)
	}
	if setup.ClientID == "" {
		t.Fatal("client_id empty")
	}
	if setup.TokenEndpointAuthMethod != "none" {
		t.Fatalf("auth method = %q, want none (advertised and preferred)", setup.TokenEndpointAuthMethod)
	}
	if setup.ClientSecret != "" {
		t.Fatalf("client_secret = %q, want empty for method none", setup.ClientSecret)
	}
	clients := as.Clients()
	if len(clients) != 1 {
		t.Fatalf("registered clients = %d, want 1", len(clients))
	}
	if clients[0].ID != setup.ClientID {
		t.Fatalf("registered id = %q, want %q", clients[0].ID, setup.ClientID)
	}
	if clients[0].ApplicationType != "web" {
		t.Fatalf("application_type = %q, want web", clients[0].ApplicationType)
	}
	if len(clients[0].RedirectURIs) != 1 || clients[0].RedirectURIs[0] != testCallbackURL {
		t.Fatalf("redirect_uris = %v, want [%s]", clients[0].RedirectURIs, testCallbackURL)
	}
	reqs := as.Requests()
	if len(reqs) != 1 || reqs[0].Path != "/register" {
		t.Fatalf("requests = %+v, want one /register", reqs)
	}
	if reqs[0].ApplicationType != "web" {
		t.Fatalf("register application_type = %q, want web", reqs[0].ApplicationType)
	}
}

func TestRegisterClientAuthMethodPreference(t *testing.T) {
	for name, methods := range map[string][]any{
		"post preferred":  {"client_secret_post"},
		"basic fallback":  {"client_secret_basic"},
		"none first":      {"client_secret_basic", "none", "client_secret_post"},
		"post over basic": {"client_secret_basic", "client_secret_post"},
	} {
		t.Run(name, func(t *testing.T) {
			as := oauthtest.Start(t, oauthtest.WithMetadataVariant(func(doc map[string]any) {
				doc["token_endpoint_auth_methods_supported"] = methods
			}))
			md := fixtureMetadata(t, as)
			setup, err := RegisterClient(context.Background(), md, testCallbackURL, "web", as.Client())
			if err != nil {
				t.Fatalf("RegisterClient error = %v", err)
			}
			var want string
			switch name {
			case "post preferred", "post over basic":
				want = "client_secret_post"
			case "basic fallback":
				want = "client_secret_basic"
			default:
				want = "none"
			}
			if setup.TokenEndpointAuthMethod != want {
				t.Fatalf("auth method = %q, want %q", setup.TokenEndpointAuthMethod, want)
			}
			if want != "none" && setup.ClientSecret == "" {
				t.Fatalf("client_secret empty for method %q", want)
			}
			clients := as.Clients()
			if len(clients) != 1 || clients[0].TokenEndpointAuthMethod != want {
				t.Fatalf("registered method = %+v, want %q", clients, want)
			}
		})
	}
}

func TestRegisterClientNoUsableAuthMethod(t *testing.T) {
	as := oauthtest.Start(t, oauthtest.WithMetadataVariant(func(doc map[string]any) {
		doc["token_endpoint_auth_methods_supported"] = []any{"client_secret_jwt"}
	}))
	_, err := RegisterClient(context.Background(), fixtureMetadata(t, as), testCallbackURL, "web", as.Client())
	if err == nil {
		t.Fatal("RegisterClient error = nil, want invalid_metadata")
	}
	assertCode(t, err, CodeInvalidMetadata)
}

func TestRegisterClientWithoutRegistrationEndpoint(t *testing.T) {
	as := oauthtest.Start(t, oauthtest.WithoutRegistration())
	md := fixtureMetadata(t, as)
	if md.RegistrationEndpoint != "" {
		t.Fatalf("registration_endpoint = %q, want empty", md.RegistrationEndpoint)
	}
	_, err := RegisterClient(context.Background(), md, testCallbackURL, "web", as.Client())
	if err == nil {
		t.Fatal("RegisterClient error = nil, want invalid_metadata")
	}
	assertCode(t, err, CodeInvalidMetadata)
}

func TestRegisterClientRejected(t *testing.T) {
	const canary = "client-secret-canary"
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_redirect_uri","detail":"` + canary + `"}`))
	})
	md := &ServerMetadata{
		Issuer:                srv.URL,
		AuthorizationEndpoint: srv.URL + "/authorize",
		TokenEndpoint:         srv.URL + "/token",
		RegistrationEndpoint:  srv.URL + "/register",
	}
	_, err := RegisterClient(context.Background(), md, testCallbackURL, "web", srv.Client())
	if err == nil {
		t.Fatal("RegisterClient error = nil, want registration_rejected")
	}
	assertCode(t, err, CodeRegistrationRejected)
	if err.Error() != "oauth: registration_rejected" {
		t.Fatalf("error text = %q, want oauth: registration_rejected", err.Error())
	}
	if strings.Contains(err.Error(), canary) {
		t.Fatal("error text leaks response body")
	}
}

func TestRegisterClientUnusableSuccessBody(t *testing.T) {
	for name, body := range map[string]string{
		"missing client_id":                   `{"client_name":"x"}`,
		"missing client_secret":               `{"client_id":"client-1"}`,
		"issued method ava cannot use":        `{"client_id":"client-1","token_endpoint_auth_method":"private_key_jwt"}`,
		"issued secret method without secret": `{"client_id":"client-1","token_endpoint_auth_method":"client_secret_post"}`,
		"not json":                            `registration crashed`,
	} {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			srv := httptest.NewTLSServer(mux)
			t.Cleanup(srv.Close)
			mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(body))
			})
			md := &ServerMetadata{
				Issuer:                srv.URL,
				AuthorizationEndpoint: srv.URL + "/authorize",
				TokenEndpoint:         srv.URL + "/token",
				RegistrationEndpoint:  srv.URL + "/register",
			}
			_, err := RegisterClient(context.Background(), md, testCallbackURL, "web", srv.Client())
			if err == nil {
				t.Fatal("RegisterClient error = nil, want registration_rejected")
			}
			assertCode(t, err, CodeRegistrationRejected)
		})
	}
}

func TestRegisterClientUsesTheIssuedAuthMethod(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		method string
		secret string
	}{
		"public client for a secret request": {
			body:   `{"client_id":"client-1","token_endpoint_auth_method":"none"}`,
			method: authMethodNone,
		},
		"stray secret dropped": {
			body:   `{"client_id":"client-1","client_secret":"s3cr3t","token_endpoint_auth_method":"none"}`,
			method: authMethodNone,
		},
		"other secret method issued": {
			body:   `{"client_id":"client-1","client_secret":"s3cr3t","token_endpoint_auth_method":"client_secret_basic"}`,
			method: authMethodBasic,
			secret: "s3cr3t",
		},
		"omitted keeps the request": {
			body:   `{"client_id":"client-1","client_secret":"s3cr3t"}`,
			method: authMethodPost,
			secret: "s3cr3t",
		},
	} {
		t.Run(name, func(t *testing.T) {
			mux := http.NewServeMux()
			srv := httptest.NewTLSServer(mux)
			t.Cleanup(srv.Close)
			mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(tc.body))
			})
			md := &ServerMetadata{
				Issuer:                            srv.URL,
				AuthorizationEndpoint:             srv.URL + "/authorize",
				TokenEndpoint:                     srv.URL + "/token",
				RegistrationEndpoint:              srv.URL + "/register",
				TokenEndpointAuthMethodsSupported: []string{authMethodBasic, authMethodPost},
			}
			setup, err := RegisterClient(context.Background(), md, testCallbackURL, "web", srv.Client())
			if err != nil {
				t.Fatalf("RegisterClient error = %v, want the issued method accepted", err)
			}
			if setup.TokenEndpointAuthMethod != tc.method || setup.ClientSecret != tc.secret {
				t.Fatalf("setup = {%s, %q}, want {%s, %q}", setup.TokenEndpointAuthMethod, setup.ClientSecret, tc.method, tc.secret)
			}
		})
	}
}

func TestClientFromMetadataDocument(t *testing.T) {
	docSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/client.json" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"client_id":"` + docSrvURL(r) + `","client_name":"ava","redirect_uris":["` + testCallbackURL + `"],"token_endpoint_auth_method":"none"}`))
	}))
	t.Cleanup(docSrv.Close)
	documentURL := docSrv.URL + "/client.json"

	as := oauthtest.Start(t, oauthtest.WithClientIDMetadataDocument(documentURL, testCallbackURL))
	md := fixtureMetadata(t, as)
	if !md.ClientIDMetadataDocumentSupported {
		t.Fatal("fixture metadata must advertise client_id_metadata_document_supported")
	}
	setup, err := ClientFromMetadataDocument(context.Background(), md, documentURL, testCallbackURL, docSrv.Client())
	if err != nil {
		t.Fatalf("ClientFromMetadataDocument error = %v", err)
	}
	if setup.ClientID != documentURL {
		t.Fatalf("client_id = %q, want %q", setup.ClientID, documentURL)
	}
	if setup.TokenEndpointAuthMethod != "none" {
		t.Fatalf("auth method = %q, want none", setup.TokenEndpointAuthMethod)
	}
	if setup.ClientSecret != "" {
		t.Fatalf("client_secret = %q, want empty", setup.ClientSecret)
	}

	// The document client must work end to end on the fixture.
	state, err := NewState()
	if err != nil {
		t.Fatalf("NewState error = %v", err)
	}
	verifier := "metadata-document-verifier-0123456789012345678901234"
	authorizeURL := AuthorizeURL(md, setup.ClientID, testCallbackURL, state, verifier, "https://mcp.example", []string{"mcp:tools"})
	loc, err := parseRedirect(as.Consent(t, authorizeURL))
	if err != nil {
		t.Fatalf("consent redirect: %v", err)
	}
	grant, err := ExchangeCode(context.Background(), md, setup, loc.Get("code"), verifier, testCallbackURL, "https://mcp.example", as.Client())
	if err != nil {
		t.Fatalf("ExchangeCode error = %v", err)
	}
	if !as.IsValidAccessToken(grant.AccessToken) {
		t.Fatal("document-client token invalid")
	}
}

// docSrvURL reconstructs the document URL inside the handler: the TLS
// server address is only stable once it is running.
func docSrvURL(r *http.Request) string {
	return "https://" + r.Host + r.URL.Path
}

func TestClientFromMetadataDocumentValidation(t *testing.T) {
	const callback = testCallbackURL
	validDoc := func(w http.ResponseWriter, clientID string, name string, redirects string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"client_id":"` + clientID + `","client_name":"` + name + `","redirect_uris":[` + redirects + `],"token_endpoint_auth_method":"none"}`))
	}
	t.Run("client id mismatch", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			validDoc(w, "https://other.example/client.json", "ava", `"`+callback+`"`)
		}))
		t.Cleanup(srv.Close)
		as := oauthtest.Start(t, oauthtest.WithClientIDMetadataDocument(srv.URL+"/client.json", callback))
		_, err := ClientFromMetadataDocument(context.Background(), fixtureMetadata(t, as), srv.URL+"/client.json", callback, srv.Client())
		if err == nil {
			t.Fatal("error = nil, want invalid_metadata")
		}
		assertCode(t, err, CodeInvalidMetadata)
	})
	t.Run("empty client name", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			validDoc(w, docSrvURL(r), "", `"`+callback+`"`)
		}))
		t.Cleanup(srv.Close)
		as := oauthtest.Start(t, oauthtest.WithClientIDMetadataDocument(srv.URL+"/client.json", callback))
		_, err := ClientFromMetadataDocument(context.Background(), fixtureMetadata(t, as), srv.URL+"/client.json", callback, srv.Client())
		if err == nil {
			t.Fatal("error = nil, want invalid_metadata")
		}
		assertCode(t, err, CodeInvalidMetadata)
	})
	t.Run("callback not registered", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			validDoc(w, docSrvURL(r), "ava", `"https://other.example/cb"`)
		}))
		t.Cleanup(srv.Close)
		as := oauthtest.Start(t, oauthtest.WithClientIDMetadataDocument(srv.URL+"/client.json", "https://other.example/cb"))
		_, err := ClientFromMetadataDocument(context.Background(), fixtureMetadata(t, as), srv.URL+"/client.json", callback, srv.Client())
		if err == nil {
			t.Fatal("error = nil, want invalid_metadata")
		}
		assertCode(t, err, CodeInvalidMetadata)
	})
	t.Run("document url not https", func(t *testing.T) {
		as := oauthtest.Start(t)
		_, err := ClientFromMetadataDocument(context.Background(), fixtureMetadata(t, as), "http://doc.example/client.json", callback, as.Client())
		if err == nil {
			t.Fatal("error = nil, want invalid_request")
		}
		assertCode(t, err, CodeInvalidRequest)
	})
	t.Run("not advertised", func(t *testing.T) {
		as := oauthtest.Start(t, oauthtest.WithMetadataVariant(func(doc map[string]any) {
			doc["client_id_metadata_document_supported"] = false
		}))
		_, err := ClientFromMetadataDocument(context.Background(), fixtureMetadata(t, as), "https://doc.example/client.json", callback, as.Client())
		if err == nil {
			t.Fatal("error = nil, want invalid_metadata")
		}
		assertCode(t, err, CodeInvalidMetadata)
	})
	t.Run("no usable auth method", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			validDoc(w, docSrvURL(r), "ava", `"`+callback+`"`)
		}))
		t.Cleanup(srv.Close)
		as := oauthtest.Start(t,
			oauthtest.WithClientIDMetadataDocument(srv.URL+"/client.json", callback),
			oauthtest.WithMetadataVariant(func(doc map[string]any) {
				doc["token_endpoint_auth_methods_supported"] = []any{"client_secret_basic"}
			}))
		_, err := ClientFromMetadataDocument(context.Background(), fixtureMetadata(t, as), srv.URL+"/client.json", callback, srv.Client())
		if err == nil {
			t.Fatal("error = nil, want invalid_metadata (document method none unsupported, no none support)")
		}
		assertCode(t, err, CodeInvalidMetadata)
	})
	t.Run("secret and jwt document methods are refused", func(t *testing.T) {
		for _, method := range []string{"client_secret_basic", "client_secret_post", "client_secret_jwt", "private_key_jwt"} {
			t.Run(method, func(t *testing.T) {
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"client_id":"` + docSrvURL(r) + `","client_name":"ava","redirect_uris":["` + callback + `"],"token_endpoint_auth_method":"` + method + `"}`))
				}))
				t.Cleanup(srv.Close)
				// The server advertises the method: acceptance would
				// still send no secret or key, so it must be refused.
				as := oauthtest.Start(t, oauthtest.WithClientIDMetadataDocument(srv.URL+"/client.json", callback),
					oauthtest.WithMetadataVariant(func(doc map[string]any) {
						doc["token_endpoint_auth_methods_supported"] = []any{"none", method}
					}))
				_, err := ClientFromMetadataDocument(context.Background(), fixtureMetadata(t, as), srv.URL+"/client.json", callback, srv.Client())
				if err == nil {
					t.Fatal("error = nil, want invalid_metadata")
				}
				assertCode(t, err, CodeInvalidMetadata)
			})
		}
	})
	t.Run("omitted document method is a public client", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"client_id":"` + docSrvURL(r) + `","client_name":"ava","redirect_uris":["` + callback + `"]}`))
		}))
		t.Cleanup(srv.Close)
		as := oauthtest.Start(t, oauthtest.WithClientIDMetadataDocument(srv.URL+"/client.json", callback))
		setup, err := ClientFromMetadataDocument(context.Background(), fixtureMetadata(t, as), srv.URL+"/client.json", callback, srv.Client())
		if err != nil {
			t.Fatalf("error = %v, want a public client", err)
		}
		if setup.TokenEndpointAuthMethod != authMethodNone || setup.ClientSecret != "" {
			t.Fatalf("setup = %+v, want none without a secret", setup)
		}
	})
}

func TestSuppliedClient(t *testing.T) {
	t.Run("secret prefers basic", func(t *testing.T) {
		as := oauthtest.Start(t)
		setup, err := SuppliedClient(fixtureMetadata(t, as), "app-1", "topsecret")
		if err != nil {
			t.Fatalf("SuppliedClient error = %v", err)
		}
		if setup.TokenEndpointAuthMethod != "client_secret_basic" {
			t.Fatalf("auth method = %q, want client_secret_basic", setup.TokenEndpointAuthMethod)
		}
		if setup.ClientSecret != "topsecret" || setup.ClientID != "app-1" {
			t.Fatalf("setup = %+v", setup)
		}
	})
	t.Run("empty secret needs none", func(t *testing.T) {
		as := oauthtest.Start(t)
		setup, err := SuppliedClient(fixtureMetadata(t, as), "app-1", "")
		if err != nil {
			t.Fatalf("SuppliedClient error = %v", err)
		}
		if setup.TokenEndpointAuthMethod != "none" {
			t.Fatalf("auth method = %q, want none", setup.TokenEndpointAuthMethod)
		}
	})
	t.Run("empty client id", func(t *testing.T) {
		as := oauthtest.Start(t)
		_, err := SuppliedClient(fixtureMetadata(t, as), "", "secret")
		if err == nil {
			t.Fatal("error = nil, want invalid_request")
		}
		assertCode(t, err, CodeInvalidRequest)
	})
	t.Run("secret without basic or post", func(t *testing.T) {
		as := oauthtest.Start(t, oauthtest.WithMetadataVariant(func(doc map[string]any) {
			doc["token_endpoint_auth_methods_supported"] = []any{"none"}
		}))
		_, err := SuppliedClient(fixtureMetadata(t, as), "app-1", "topsecret")
		if err == nil {
			t.Fatal("error = nil, want invalid_metadata")
		}
		assertCode(t, err, CodeInvalidMetadata)
	})
	t.Run("empty secret without none", func(t *testing.T) {
		as := oauthtest.Start(t, oauthtest.WithMetadataVariant(func(doc map[string]any) {
			doc["token_endpoint_auth_methods_supported"] = []any{"client_secret_basic"}
		}))
		_, err := SuppliedClient(fixtureMetadata(t, as), "app-1", "")
		if err == nil {
			t.Fatal("error = nil, want invalid_metadata")
		}
		assertCode(t, err, CodeInvalidMetadata)
	})
	t.Run("post when basic unsupported", func(t *testing.T) {
		as := oauthtest.Start(t, oauthtest.WithMetadataVariant(func(doc map[string]any) {
			doc["token_endpoint_auth_methods_supported"] = []any{"client_secret_post"}
		}))
		setup, err := SuppliedClient(fixtureMetadata(t, as), "app-1", "topsecret")
		if err != nil {
			t.Fatalf("SuppliedClient error = %v", err)
		}
		if setup.TokenEndpointAuthMethod != "client_secret_post" {
			t.Fatalf("auth method = %q, want client_secret_post", setup.TokenEndpointAuthMethod)
		}
	})
}
