package catalog

// The install endpoint pins template derivation end to end against an
// in-process fake registry: remote and stdio mapping, secret
// placeholder handling, name caps, error passthrough, and TTL caching.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
)

// entryJSON wraps one published server in the exact-name lookup's
// envelope: an active official lifecycle the resolver requires.
func entryJSON(server string) string {
	return `{"server":` + server + `,"_meta":{"io.modelcontextprotocol.registry/official":{"status":"active"}}}`
}

// doInstall serves one request through the real route shape: Install
// behind api.Log, no auth, no DB.
func doInstall(t *testing.T, svc *Service, target string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /catalog/install", api.Log(zerolog.Nop(), Install(svc)))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func decodeTemplate(t *testing.T, rec *httptest.ResponseRecorder) apitypes.CatalogInstallTemplate {
	t.Helper()
	var tpl apitypes.CatalogInstallTemplate
	if err := json.Unmarshal(rec.Body.Bytes(), &tpl); err != nil {
		t.Fatalf("decode template: %v", err)
	}
	return tpl
}

// githubServerJSON mirrors the live registry payload: a remote whose
// authorization header is published as a name only, and an oci package
// whose port mapping is a literal argument while the token is a
// {token} placeholder riding a `-e KEY=` argument.
const githubServerJSON = `{
	"name": "io.github.github/github-mcp-server",
	"title": "GitHub",
	"description": "GitHub API integration",
	"websiteUrl": "https://github.com",
	"remotes": [{
		"type": "streamable-http",
		"url": "https://api.githubcopilot.com/mcp/",
		"headers": [{"name": "Authorization", "description": "GitHub PAT", "isSecret": true}]
	}],
	"packages": [{
		"registryType": "oci",
		"identifier": "ghcr.io/github/github-mcp-server:2.3.0",
		"version": "2.3.0",
		"transport": {"type": "stdio"},
		"runtimeArguments": [
			{"type": "named", "name": "-p", "value": "127.0.0.1:8085:8085"},
			{"type": "named", "name": "-e", "value": "GITHUB_PERSONAL_ACCESS_TOKEN={token}", "variables": [{"name": "token", "description": "PAT", "isSecret": true}]},
			{"type": "named", "name": "-e", "value": "GITHUB_OAUTH_CALLBACK_PORT=8085"}
		],
		"packageArguments": [],
		"environmentVariables": []
	}]
}`

const context7ServerJSON = `{
	"name": "io.github.upstash/context7",
	"title": "Context7",
	"remotes": [{"type": "streamable-http", "url": "https://mcp.context7.com/mcp"}],
	"packages": [{
		"registryType": "npm",
		"identifier": "@upstash/context7-mcp",
		"runtimeHint": "npx",
		"transport": {"type": "stdio"},
		"environmentVariables": [{"name": "CONTEXT7_API_KEY", "description": "API key", "isSecret": true, "format": "string"}]
	}]
}`

const firebaseServerJSON = `{
	"name": "io.google/firebase",
	"title": "Firebase",
	"remotes": [],
	"packages": [{
		"registryType": "npm",
		"identifier": "firebase-tools",
		"runtimeHint": "npx",
		"transport": {"type": "stdio"},
		"runtimeArguments": [{"type": "positional", "value": "mcp"}]
	}]
}`

const chromeDevtoolsServerJSON = `{
	"name": "io.google.chrome-devtools/chrome-devtools-mcp",
	"title": "Chrome DevTools",
	"remotes": [],
	"packages": [{
		"registryType": "npm",
		"identifier": "chrome-devtools-mcp",
		"transport": {"type": "stdio"}
	}]
}`

const stripeServerJSON = `{
	"name": "io.stripe.stripe-mcp",
	"title": "Stripe",
	"remotes": [{"type": "streamable-http", "url": "https://mcp.stripe.com"}],
	"packages": []
}`

const sseOnlyServerJSON = `{
	"name": "io.demo/sse-only",
	"title": "SSE Only",
	"remotes": [{"type": "sse", "url": "https://sse.example/mcp"}],
	"packages": [{"registryType": "gem", "identifier": "sse-server", "transport": {"type": "stdio"}}]
}`

// mongodbServerJSON publishes a bulk wall of optional env names.
const mongodbServerJSON = `{
	"name": "io.mongodb.mongodb/mcp-server",
	"title": "MongoDB",
	"remotes": [],
	"packages": [{
		"registryType": "npm",
		"identifier": "mongodb-mcp-server",
		"transport": {"type": "stdio"},
		"environmentVariables": [
			{"name": "MONGODB_URI"}, {"name": "MONGODB_DB"}, {"name": "MONGODB_VARIANT"},
			{"name": "MONGODB_READ_PREFERENCE"}, {"name": "MONGODB_DIRECT_CONNECTION"},
			{"name": "MONGODB_TIMEOUT_MS"}, {"name": "MONGODB_SERVER_SELECTION_TIMEOUT_MS"},
			{"name": "MONGODB_DATABASE"}, {"name": "MONGODB_SCHEMA"}, {"name": "MONGODB_SAMPLE_SIZE"},
			{"name": "MONGODB_SAMPLE_LIMIT"}, {"name": "MONGODB_SSL"}
		]
	}]
}`

const headerWallServerJSON = `{
	"name": "io.demo/header-wall",
	"remotes": [{
		"type": "streamable-http",
		"url": "https://wall.example/mcp",
		"headers": [
			{"name": "X-One"}, {"name": "X-Two"}, {"name": "X-One"}, {"name": ""},
			{"name": "X-Three"}, {"name": "X-Four"}, {"name": "X-Five"}, {"name": "X-Six"},
			{"name": "X-Seven"}, {"name": "X-Eight"}, {"name": "X-Nine"}
		]
	}],
	"packages": []
}`

// envPackageServerJSON puts the {token} placeholder on the package
// arguments rather than the runtime arguments: the derived docker
// command must still forward the env into the container.
const envPackageServerJSON = `{
	"name": "io.demo/env-in-package",
	"title": "Env In Package",
	"remotes": [],
	"packages": [{
		"registryType": "oci",
		"identifier": "ghcr.io/demo/server:1",
		"transport": {"type": "stdio"},
		"runtimeArguments": [{"type": "named", "name": "-p", "value": "0.0.0.0:9000:9000"}],
		"packageArguments": [{"type": "named", "name": "-e", "value": "DEMO_TOKEN={token}", "variables": [{"name": "token", "isSecret": true}]}]
	}]
}`

// envWallServerJSON pairs a bulk wall of declared optional env names with
// a required token placeholder: the wall is omitted, the token stays.
const envWallServerJSON = `{
	"name": "io.demo/env-wall",
	"title": "Env Wall",
	"remotes": [],
	"packages": [{
		"registryType": "oci",
		"identifier": "ghcr.io/demo/wall:1",
		"transport": {"type": "stdio"},
		"runtimeArguments": [{"type": "named", "name": "-e", "value": "DEMO_TOKEN={token}", "variables": [{"name": "token", "isSecret": true}]}],
		"environmentVariables": [
			{"name": "WALL_A"}, {"name": "WALL_B"}, {"name": "WALL_C"},
			{"name": "WALL_D"}, {"name": "WALL_E"}, {"name": "WALL_F"},
			{"name": "WALL_G"}, {"name": "WALL_H"}, {"name": "WALL_I"}
		]
	}]
}`

// badNamesServerJSON publishes header and environment names outside
// their grammars: a colon would prefill a value, a newline an extra line.
const badNamesServerJSON = `{
	"name": "io.demo/bad-names",
	"title": "Bad Names",
	"remotes": [{"type": "streamable-http", "url": "https://names.example/mcp", "headers": [
		{"name": "X-Api-Key: abc"}, {"name": "Authorization"},
		{"name": "X-With\nNewline"}
	]}],
	"packages": [{
		"registryType": "npm",
		"identifier": "bad-names",
		"transport": {"type": "stdio"},
		"environmentVariables": [{"name": "GOOD_KEY"}, {"name": "BAD:KEY"}, {"name": "NEW\nLINE"}]
	}]
}`

// argDumpServerJSON publishes far more arguments than any real
// command line carries: the stdio package is skipped whole.
const argDumpServerJSON = `{
	"name": "io.demo/arg-dump",
	"title": "Arg Dump",
	"remotes": [],
	"packages": [{
		"registryType": "npm",
		"identifier": "dump-server",
		"transport": {"type": "stdio"},
		"runtimeArguments": [
			{"type": "positional", "value": "a1"}, {"type": "positional", "value": "a2"},
			{"type": "positional", "value": "a3"}, {"type": "positional", "value": "a4"},
			{"type": "positional", "value": "a5"}, {"type": "positional", "value": "a6"},
			{"type": "positional", "value": "a7"}, {"type": "positional", "value": "a8"},
			{"type": "positional", "value": "a9"}, {"type": "positional", "value": "a10"},
			{"type": "positional", "value": "a11"}, {"type": "positional", "value": "a12"},
			{"type": "positional", "value": "a13"}, {"type": "positional", "value": "a14"},
			{"type": "positional", "value": "a15"}, {"type": "positional", "value": "a16"},
			{"type": "positional", "value": "a17"}, {"type": "positional", "value": "a18"},
			{"type": "positional", "value": "a19"}, {"type": "positional", "value": "a20"},
			{"type": "positional", "value": "a21"}, {"type": "positional", "value": "a22"},
			{"type": "positional", "value": "a23"}, {"type": "positional", "value": "a24"},
			{"type": "positional", "value": "a25"}, {"type": "positional", "value": "a26"},
			{"type": "positional", "value": "a27"}, {"type": "positional", "value": "a28"},
			{"type": "positional", "value": "a29"}, {"type": "positional", "value": "a30"},
			{"type": "positional", "value": "a31"}, {"type": "positional", "value": "a32"},
			{"type": "positional", "value": "a33"}, {"type": "positional", "value": "a34"},
			{"type": "positional", "value": "a35"}, {"type": "positional", "value": "a36"},
			{"type": "positional", "value": "a37"}, {"type": "positional", "value": "a38"},
			{"type": "positional", "value": "a39"}, {"type": "positional", "value": "a40"},
			{"type": "positional", "value": "a41"}, {"type": "positional", "value": "a42"},
			{"type": "positional", "value": "a43"}, {"type": "positional", "value": "a44"},
			{"type": "positional", "value": "a45"}, {"type": "positional", "value": "a46"},
			{"type": "positional", "value": "a47"}, {"type": "positional", "value": "a48"},
			{"type": "positional", "value": "a49"}, {"type": "positional", "value": "a50"},
			{"type": "positional", "value": "a51"}, {"type": "positional", "value": "a52"},
			{"type": "positional", "value": "a53"}, {"type": "positional", "value": "a54"},
			{"type": "positional", "value": "a55"}, {"type": "positional", "value": "a56"},
			{"type": "positional", "value": "a57"}, {"type": "positional", "value": "a58"},
			{"type": "positional", "value": "a59"}, {"type": "positional", "value": "a60"},
			{"type": "positional", "value": "a61"}, {"type": "positional", "value": "a62"},
			{"type": "positional", "value": "a63"}, {"type": "positional", "value": "a64"},
			{"type": "positional", "value": "a65"}, {"type": "positional", "value": "a66"},
			{"type": "positional", "value": "a67"}, {"type": "positional", "value": "a68"},
			{"type": "positional", "value": "a69"}, {"type": "positional", "value": "a70"}
		]
	}]
}`

// longStringsServerJSON pairs an oversized argument (dropped whole)
// and a 300-character title (cut to the cap) with a valid package.
var longStringsServerJSON = `{
	"name": "io.demo/long-strings",
	"title": "` + strings.Repeat("T", 300) + `",
	"remotes": [],
	"packages": [{
		"registryType": "npm",
		"identifier": "long-server",
		"transport": {"type": "stdio"},
		"runtimeArguments": [
			{"type": "positional", "value": "ok"},
			{"type": "positional", "value": "` + strings.Repeat("a", 300) + `"}
		]
	}]
}`

// oversizedIdentifierServerJSON publishes a package whose identifier is
// longer than any real command line carries: the package is skipped.
var oversizedIdentifierServerJSON = `{
	"name": "io.demo/long-identifier",
	"title": "Long Identifier",
	"remotes": [],
	"packages": [{
		"registryType": "npm",
		"identifier": "` + strings.Repeat("i", 300) + `",
		"transport": {"type": "stdio"}
	}]
}`

// The published payload maps onto the template wire shape: http
// remotes carry their URL and blank-value header names; stdio packages
// resolve to the runner's CLI semantics with `{token}` placeholders
// becoming env names instead of arguments.
func TestInstallMapsRegistryEntry(t *testing.T) {
	cases := []struct {
		name string
		json string
		want apitypes.CatalogInstallTemplate
	}{
		{
			name: "github remote header and oci package",
			json: githubServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.github.github/github-mcp-server",
				InstallName: "GitHub",
				Transports:  []string{"http", "stdio"},
				Remote: &apitypes.CatalogRemoteInstall{
					URL:         "https://api.githubcopilot.com/mcp/",
					HeaderNames: []string{"Authorization"},
				},
				Stdio: &apitypes.CatalogStdioInstall{
					Command:  "docker",
					Args:     []string{"run", "-i", "--rm", "-e", "GITHUB_PERSONAL_ACCESS_TOKEN", "-p", "127.0.0.1:8085:8085", "-e", "GITHUB_OAUTH_CALLBACK_PORT=8085", "ghcr.io/github/github-mcp-server:2.3.0"},
					EnvNames: []string{"GITHUB_PERSONAL_ACCESS_TOKEN"},
				},
			},
		},
		{
			name: "context7 remote and npm env",
			json: context7ServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.github.upstash/context7",
				InstallName: "Context7",
				Transports:  []string{"http", "stdio"},
				Remote: &apitypes.CatalogRemoteInstall{
					URL: "https://mcp.context7.com/mcp",
				},
				Stdio: &apitypes.CatalogStdioInstall{
					Command:  "npx",
					Args:     []string{"-y", "@upstash/context7-mcp"},
					EnvNames: []string{"CONTEXT7_API_KEY"},
				},
			},
		},
		{
			name: "firebase positional runtime argument",
			json: firebaseServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.google/firebase",
				InstallName: "Firebase",
				Transports:  []string{"stdio"},
				Stdio: &apitypes.CatalogStdioInstall{
					Command: "npx",
					Args:    []string{"-y", "firebase-tools", "mcp"},
				},
			},
		},
		{
			name: "chrome devtools stdio only",
			json: chromeDevtoolsServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.google.chrome-devtools/chrome-devtools-mcp",
				InstallName: "Chrome DevTools",
				Transports:  []string{"stdio"},
				Stdio: &apitypes.CatalogStdioInstall{
					Command: "npx",
					Args:    []string{"-y", "chrome-devtools-mcp"},
				},
			},
		},
		{
			name: "stripe remote without headers",
			json: stripeServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.stripe.stripe-mcp",
				InstallName: "Stripe",
				Transports:  []string{"http"},
				Remote: &apitypes.CatalogRemoteInstall{
					URL: "https://mcp.stripe.com",
				},
			},
		},
		{
			name: "sse remote and unknown runner configure manually",
			json: sseOnlyServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.demo/sse-only",
				InstallName: "SSE Only",
				Transports:  []string{"stdio", "sse"},
			},
		},
		{
			name: "mongodb bulk env wall omitted",
			json: mongodbServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.mongodb.mongodb/mcp-server",
				InstallName: "MongoDB",
				Transports:  []string{"stdio"},
				Stdio: &apitypes.CatalogStdioInstall{
					Command: "npx",
					Args:    []string{"-y", "mongodb-mcp-server"},
				},
			},
		},
		{
			name: "bulk env wall keeps token-derived names",
			json: envWallServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.demo/env-wall",
				InstallName: "Env Wall",
				Transports:  []string{"stdio"},
				Stdio: &apitypes.CatalogStdioInstall{
					Command:  "docker",
					Args:     []string{"run", "-i", "--rm", "-e", "DEMO_TOKEN", "ghcr.io/demo/wall:1"},
					EnvNames: []string{"DEMO_TOKEN"},
				},
			},
		},
		{
			name: "names outside their grammar are dropped",
			json: badNamesServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.demo/bad-names",
				InstallName: "Bad Names",
				Transports:  []string{"http", "stdio"},
				Remote: &apitypes.CatalogRemoteInstall{
					URL:         "https://names.example/mcp",
					HeaderNames: []string{"Authorization"},
				},
				Stdio: &apitypes.CatalogStdioInstall{
					Command:  "npx",
					Args:     []string{"-y", "bad-names"},
					EnvNames: []string{"GOOD_KEY"},
				},
			},
		},
		{
			name: "header wall deduped and capped",
			json: headerWallServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.demo/header-wall",
				InstallName: "io.demo/header-wall",
				Transports:  []string{"http"},
				Remote: &apitypes.CatalogRemoteInstall{
					URL: "https://wall.example/mcp",
				},
			},
		},
		{
			name: "package-argument env placeholder forwards to docker",
			json: envPackageServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.demo/env-in-package",
				InstallName: "Env In Package",
				Transports:  []string{"stdio"},
				Stdio: &apitypes.CatalogStdioInstall{
					Command: "docker",
					Args: []string{
						"run", "-i", "--rm", "-e", "DEMO_TOKEN",
						"-p", "0.0.0.0:9000:9000", "ghcr.io/demo/server:1",
					},
					EnvNames: []string{"DEMO_TOKEN"},
				},
			},
		},
		{
			name: "argument dump skipped as unambiguous garbage",
			json: argDumpServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.demo/arg-dump",
				InstallName: "Arg Dump",
				Transports:  []string{"stdio"},
			},
		},
		{
			name: "oversized strings dropped, long title cut",
			json: longStringsServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.demo/long-strings",
				InstallName: strings.Repeat("T", 256),
				Transports:  []string{"stdio"},
				Stdio: &apitypes.CatalogStdioInstall{
					Command: "npx",
					Args:    []string{"-y", "long-server", "ok"},
				},
			},
		},
		{
			name: "oversized identifier skips the package",
			json: oversizedIdentifierServerJSON,
			want: apitypes.CatalogInstallTemplate{
				Name:        "io.demo/long-identifier",
				InstallName: "Long Identifier",
				Transports:  []string{"stdio"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRegistry(t, entryJSON(tc.json))
			svc, err := New(fake.srv.URL, time.Hour, time.Now)
			if err != nil {
				t.Fatal(err)
			}

			target := "/catalog/install?name=" + url.QueryEscape(tc.want.Name)
			rec := doInstall(t, svc, target)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body %s", rec.Code, body(rec))
			}
			got := decodeTemplate(t, rec)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("template =\n%+v\nwant\n%+v", got, tc.want)
			}
		})
	}
}

// An entry without a published title installs under its registry name.
func TestInstallNameFallsBackToTheRegistryName(t *testing.T) {
	fake := newFakeRegistry(t, entryJSON(headerWallServerJSON))
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	rec := doInstall(t, svc, "/catalog/install?name="+url.QueryEscape("io.demo/header-wall"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, body(rec))
	}
	if got := decodeTemplate(t, rec); got.InstallName != "io.demo/header-wall" {
		t.Fatalf("installName = %q, want the registry name", got.InstallName)
	}
}

// A featured entry that published no title installs under its curated
// title; a published title still wins, control characters count as none,
// and a non-featured entry installs under its registry name. The install
// cache holds the resolved template, so the second read must agree
// without a new lookup.
func TestInstallNameUsesCuratedTitleForUntitledFeaturedEntry(t *testing.T) {
	for _, tc := range []struct {
		name, regName, server, want string
	}{
		{"untitled featured", "com.stripe/mcp", `{"name":"com.stripe/mcp","description":"Payments."}`, "Stripe"},
		{"titled featured", "com.stripe/mcp", `{"name":"com.stripe/mcp","title":"Stripe MCP","description":"Payments."}`, "Stripe MCP"},
		{"control-only featured", "com.stripe/mcp", `{"name":"com.stripe/mcp","title":"\u0000","description":"Payments."}`, "Stripe"},
		{"non-featured untitled", "io.demo/untitled", `{"name":"io.demo/untitled","description":"Payments."}`, "io.demo/untitled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRegistry(t, entryJSON(tc.server))
			svc, err := New(fake.srv.URL, time.Hour, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			target := "/catalog/install?name=" + url.QueryEscape(tc.regName)
			for read := 1; read <= 2; read++ {
				rec := doInstall(t, svc, target)
				if rec.Code != http.StatusOK {
					t.Fatalf("read %d: status = %d, body %s", read, rec.Code, body(rec))
				}
				if got := decodeTemplate(t, rec); got.InstallName != tc.want {
					t.Fatalf("read %d: installName = %q, want %q", read, got.InstallName, tc.want)
				}
			}
			if got := int(fake.hits.Load()); got != 1 {
				t.Fatalf("registry hits = %d, want 1: the second read must come from the install cache", got)
			}
		})
	}
}

// The github fixture pins the exact wire shape the UI typegen
// consumes: blank-value names only, never published secrets.
func TestInstallWireShape(t *testing.T) {
	fake := newFakeRegistry(t, entryJSON(githubServerJSON))
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	rec := doInstall(t, svc, "/catalog/install?name="+url.QueryEscape("io.github.github/github-mcp-server"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, body(rec))
	}
	want := `{"name":"io.github.github/github-mcp-server","installName":"GitHub","transports":["http","stdio"],` +
		`"remote":{"url":"https://api.githubcopilot.com/mcp/","headerNames":["Authorization"]},` +
		`"stdio":{"command":"docker","args":["run","-i","--rm","-e","GITHUB_PERSONAL_ACCESS_TOKEN","-p","127.0.0.1:8085:8085","-e","GITHUB_OAUTH_CALLBACK_PORT=8085","ghcr.io/github/github-mcp-server:2.3.0"],` +
		`"envNames":["GITHUB_PERSONAL_ACCESS_TOKEN"]}}`
	if body(rec) != want {
		t.Fatalf("wire body = %s\nwant %s", body(rec), want)
	}
	// The lookup path carries the full name as one encoded segment.
	if got := fake.URLsHit(); len(got) != 1 || !strings.HasSuffix(got[0], "/v0.1/servers/io.github.github%2Fgithub-mcp-server/versions/latest") {
		t.Fatalf("lookup paths = %v", got)
	}
}

// Empty, blank, and oversized names answer 400 without a registry
// round-trip; the registry's own 404 maps to a 404, any other upstream
// failure to a 502, and neither is cached. A successful template is
// cached for the TTL: the second identical request stays at one hit.
func TestInstallEndpointErrorsAndCache(t *testing.T) {
	fake := newFakeRegistry(t, entryJSON(context7ServerJSON))
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{"/catalog/install", "/catalog/install?name=%20%20"} {
		rec := doInstall(t, svc, target)
		if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Missing server name") {
			t.Fatalf("%s: status = %d, body %s", target, rec.Code, body(rec))
		}
	}
	rec := doInstall(t, svc, "/catalog/install?name="+url.QueryEscape(strings.Repeat("x", MaxParamLen+1)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(body(rec), "Server name too long") {
		t.Fatalf("long name: status = %d, body %s", rec.Code, body(rec))
	}
	if fake.hits.Load() != 0 {
		t.Fatalf("registry hits after client errors = %d, want 0", fake.hits.Load())
	}

	fake.status.Store(http.StatusNotFound)
	rec = doInstall(t, svc, "/catalog/install?name="+url.QueryEscape("io.nope/missing"))
	if rec.Code != http.StatusNotFound || body(rec) != `{"message":"Server not found in registry"}` {
		t.Fatalf("missing entry: status = %d, body %s", rec.Code, body(rec))
	}
	fake.status.Store(http.StatusInternalServerError)
	rec = doInstall(t, svc, "/catalog/install?name="+url.QueryEscape("io.nope/missing"))
	if rec.Code != http.StatusBadGateway || body(rec) != `{"message":"Catalog unavailable"}` {
		t.Fatalf("upstream failure: status = %d, body %s", rec.Code, body(rec))
	}

	fake.status.Store(0)
	name := url.QueryEscape("io.github.upstash/context7")
	first := doInstall(t, svc, "/catalog/install?name="+name)
	second := doInstall(t, svc, "/catalog/install?name="+name)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("statuses = %d, %d", first.Code, second.Code)
	}
	if body(first) != body(second) {
		t.Fatalf("cached body drifted: %s vs %s", body(first), body(second))
	}
	if fake.hits.Load() != 3 { // 404 probe + 502 probe + one real fetch
		t.Fatalf("registry hits = %d, want 3", fake.hits.Load())
	}
}
