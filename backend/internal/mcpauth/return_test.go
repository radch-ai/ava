package mcpauth

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend/apitypes"
)

// testServerID is an opaque server id: the return helpers never parse it.
const testServerID = "3f2b9c1e-8a4d-4c7e-9f1a-2b5d8e6c0a3f"

// Only the plugin route families are valid return locations, as
// relative paths: a failed sign-in sends the browser exactly there.
func TestValidateReturnTo(t *testing.T) {
	yes := []string{
		"/plugins/catalog",
		"/plugins/catalog?source=registry&search=gmail&page=2",
		"/plugins/catalog#installed",
		"/plugins/catalog/aW8uZ2l0aHViLnVwc3Rhc2gvY29udGV4dDc",
		"/plugins/installed/mcp/helper-server",
	}
	no := []string{
		"/plugins", "", "plugins", "//evil.example/plugins", "https://evil.example/plugins",
		"/plugins/..%2F..%2Fadmin", "/plugins/../admin", "/plugins\\..\\admin",
		"/plugins/catalog/", "/plugins/installed/mcp/", "/plugins/installed/tool/x",
		"/plugins/catalog/a/b", "/plugins/other", "/agents", "/plugins\n",
		"/plugins/catalog/.", "/plugins/catalog/%2e", "/plugins/installed/mcp/.",
		"/plugins/catalog?x=" + strings.Repeat("a", 2048),
	}
	for _, raw := range yes {
		if got, err := ValidateReturnTo(raw); err != nil || got != raw {
			t.Fatalf("ValidateReturnTo(%q) = %q, %v; want accepted unchanged", raw, got, err)
		}
	}
	for _, raw := range no {
		if _, err := ValidateReturnTo(raw); !errors.Is(err, ErrReturnTo) {
			t.Fatalf("ValidateReturnTo(%q) accepted: %v", raw, err)
		}
	}
}

// The failure return keeps the page's own navigation data, carries
// exactly one static outcome marker, and names the plugin the browser
// was trying to connect.
func TestReturnURLs(t *testing.T) {
	got := ReturnURL("/plugins/catalog?source=featured&page=2#x", ReasonDenied, "")
	if want := "/plugins/catalog?oauth_error=denied&page=2&source=featured#x"; got != want {
		t.Fatalf("ReturnURL = %q, want %q", got, want)
	}
	if got := ReturnURL("/plugins/catalog?oauth_error=stale", ReasonExpired, ""); got != "/plugins/catalog?oauth_error=expired" {
		t.Fatalf("ReturnURL = %q, want the marker replaced", got)
	}
	if got := ReturnURL("/plugins/catalog?oauth_name=Stale", ReasonDenied, ""); got != "/plugins/catalog?oauth_error=denied" {
		t.Fatalf("ReturnURL = %q, want the stale name dropped", got)
	}
	// A location that arrived carrying a success marker must not keep it
	// next to the failure: the UI reads the failure.
	if got := ReturnURL("/plugins/installed/mcp/s1?oauth=connected", ReasonDenied, ""); got != "/plugins/installed/mcp/s1?oauth_error=denied" {
		t.Fatalf("ReturnURL = %q, want the stale success marker dropped", got)
	}
	named := ReturnURL("/plugins/catalog", ReasonVerifyFailed, "Fixture Remote")
	u, err := url.Parse(named)
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("oauth_name") != "Fixture Remote" || u.Query().Get("oauth_error") != ReasonVerifyFailed ||
		!strings.Contains(named, "oauth_name=Fixture+Remote") {
		t.Fatalf("named ReturnURL = %q", named)
	}
	if got := InstalledURL(testServerID); got != "/plugins/installed/mcp/"+testServerID+"?oauth=connected" {
		t.Fatalf("InstalledURL = %q", got)
	}
}

// The failure return names the plugin with the title the catalog shows;
// a server target has no catalog identity and stays unnamed.
func TestTargetDisplayName(t *testing.T) {
	catalog := Target{Name: "fallback", Detail: &apitypes.CatalogServerDetail{Name: "io.github.x/remote", Title: "Fixture Remote"}}
	if got := catalog.DisplayName(); got != "Fixture Remote" {
		t.Fatalf("DisplayName with a title = %q", got)
	}
	untitled := Target{Detail: &apitypes.CatalogServerDetail{Name: "io.github.x/remote"}}
	if got := untitled.DisplayName(); got != "io.github.x/remote" {
		t.Fatalf("DisplayName without a title = %q", got)
	}
	if got := (Target{Ref: testServerID}).DisplayName(); got != "" {
		t.Fatalf("DisplayName for a server target = %q, want empty", got)
	}
}
