package catalog

// OAuth capability composition on the detail read: authored Featured
// values pass through untouched, non-curated HTTP entries are probed
// fresh per request, and listing sources never probe.

import (
	"context"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// oauthEntryJSON is a non-curated server with one streamable-http remote.
const oauthEntryJSON = `{
	"name": "io.github.oauth/fixture",
	"title": "OAuth Fixture",
	"description": "x",
	"version": "1.0.0",
	"remotes": [{"type": "streamable-http", "url": "https://mcp.oauth-fixture.example/mcp"}]
}`

func TestDetailUsesAuthoredFeaturedCapability(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"io.github.upstash/context7", true},
		{"com.supabase/mcp", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := `{"name":"` + tc.name + `","description":"x","version":"1.0.0"}`
			svc, _ := newDetailService(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(entryJSON(server)))
			})
			var probes atomic.Int32
			svc.probe = func(context.Context, string) *bool { probes.Add(1); return nil }
			got := decodeDetail(t, doDetail(t, svc, "/catalog/server?name="+url.QueryEscape(tc.name)))
			if got.OAuthSupported == nil || *got.OAuthSupported != tc.want {
				t.Fatalf("oauthSupported = %v, want %v", got.OAuthSupported, tc.want)
			}
			if probes.Load() != 0 {
				t.Fatalf("featured detail probed %d times, want 0", probes.Load())
			}
		})
	}
}

func TestDetailProbesSelectedHTTPRemote(t *testing.T) {
	svc, _ := newDetailService(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(entryJSON(oauthEntryJSON)))
	})
	var probes atomic.Int32
	svc.probe = func(_ context.Context, endpoint string) *bool {
		probes.Add(1)
		if endpoint != "https://mcp.oauth-fixture.example/mcp" {
			t.Errorf("probed endpoint = %q, want the published remote", endpoint)
		}
		supported := true
		return &supported
	}
	got := decodeDetail(t, doDetail(t, svc, "/catalog/server?name="+url.QueryEscape("io.github.oauth/fixture")))
	if got.OAuthSupported == nil || !*got.OAuthSupported {
		t.Fatalf("oauthSupported = %v, want true", got.OAuthSupported)
	}
	if probes.Load() != 1 {
		t.Fatalf("probes = %d, want 1", probes.Load())
	}
}

func TestMetadataSkipsOAuthProbe(t *testing.T) {
	svc, _ := newDetailService(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(entryJSON(oauthEntryJSON)))
	})
	var probes atomic.Int32
	svc.probe = func(context.Context, string) *bool { probes.Add(1); return nil }
	got, err := svc.Metadata(context.Background(), "io.github.oauth/fixture")
	if err != nil {
		t.Fatalf("metadata: %v", err)
	}
	if got.OAuthSupported != nil {
		t.Fatalf("metadata reported oauthSupported = %v", *got.OAuthSupported)
	}
	if probes.Load() != 0 {
		t.Fatalf("metadata probed %d times, want 0", probes.Load())
	}
}

func TestDetailPlaintextRemoteIsNotProbed(t *testing.T) {
	const plain = `{
		"name": "io.github.oauth/plaintext",
		"title": "Plaintext Fixture",
		"description": "x",
		"version": "1.0.0",
		"remotes": [{"type": "streamable-http", "url": "http://mcp.oauth-fixture.example/mcp"}]
	}`
	svc, _ := newDetailService(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(entryJSON(plain)))
	})
	var probes atomic.Int32
	svc.probe = func(context.Context, string) *bool { probes.Add(1); return nil }
	got := decodeDetail(t, doDetail(t, svc, "/catalog/server?name="+url.QueryEscape("io.github.oauth/plaintext")))
	if got.OAuthSupported == nil || *got.OAuthSupported {
		t.Fatalf("oauthSupported = %v, want explicit false", got.OAuthSupported)
	}
	if probes.Load() != 0 {
		t.Fatalf("a plaintext remote was probed %d times", probes.Load())
	}
}

func TestDetailInconclusiveProbeIsOmitted(t *testing.T) {
	svc, _ := newDetailService(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(entryJSON(oauthEntryJSON)))
	})
	svc.probe = func(context.Context, string) *bool { return nil }
	got := decodeDetail(t, doDetail(t, svc, "/catalog/server?name="+url.QueryEscape("io.github.oauth/fixture")))
	if got.OAuthSupported != nil {
		t.Fatalf("oauthSupported = %v, want omitted", *got.OAuthSupported)
	}
}

func TestDetailNoHTTPRemoteIsExplicitFalse(t *testing.T) {
	server := `{"name":"io.github.stdio/fixture","description":"x","version":"1.0.0"}`
	svc, _ := newDetailService(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(entryJSON(server)))
	})
	var probes atomic.Int32
	svc.probe = func(context.Context, string) *bool { probes.Add(1); return nil }
	got := decodeDetail(t, doDetail(t, svc, "/catalog/server?name="+url.QueryEscape("io.github.stdio/fixture")))
	if got.OAuthSupported == nil || *got.OAuthSupported {
		t.Fatalf("oauthSupported = %v, want explicit false", got.OAuthSupported)
	}
	if probes.Load() != 0 {
		t.Fatalf("probes = %d, want 0 for an entry without an HTTP endpoint", probes.Load())
	}
}

// Display facts are cached; the capability is not — a second detail read
// probes again while the registry is asked once.
func TestDetailRecomposesCapabilityOnDisplayCacheHit(t *testing.T) {
	svc, hits := newDetailService(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(entryJSON(oauthEntryJSON)))
	})
	var probes atomic.Int32
	svc.probe = func(context.Context, string) *bool {
		probes.Add(1)
		supported := true
		return &supported
	}
	target := "/catalog/server?name=" + url.QueryEscape("io.github.oauth/fixture")
	for i := range 2 {
		if rec := doDetail(t, svc, target); rec.Code != http.StatusOK {
			t.Fatalf("detail %d status = %d", i, rec.Code)
		}
	}
	if probes.Load() != 2 {
		t.Fatalf("probes = %d, want 2 (fresh per request)", probes.Load())
	}
	if hits.Load() != 1 {
		t.Fatalf("registry hits = %d, want 1 (display facts cached)", hits.Load())
	}
}

func TestListingsNeverProbe(t *testing.T) {
	fake := newFakeRegistry(t, registryPageJSON)
	svc, err := New(fake.srv.URL, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	var probes atomic.Int32
	svc.probe = func(context.Context, string) *bool { probes.Add(1); return nil }

	registry := decode(t, do(t, svc, "/catalog/servers"))
	if len(registry.Servers) == 0 {
		t.Fatal("registry listing empty")
	}
	for _, entry := range registry.Servers {
		if entry.OAuthSupported != nil {
			t.Fatalf("registry row %q carries oauthSupported", entry.Name)
		}
	}

	featured := decode(t, do(t, svc, "/catalog/servers?source=featured"))
	if len(featured.Servers) == 0 {
		t.Fatal("featured listing empty")
	}
	for _, entry := range featured.Servers {
		if entry.OAuthSupported == nil {
			t.Fatalf("featured row %q missing authored oauthSupported", entry.Name)
		}
	}
	first := featured.Servers[0]
	if first.Name != "io.github.github/github-mcp-server" || !*first.OAuthSupported {
		t.Fatalf("first featured row = %q support %v", first.Name, first.OAuthSupported)
	}

	if probes.Load() != 0 {
		t.Fatalf("listing probed %d endpoints, want 0", probes.Load())
	}
}
