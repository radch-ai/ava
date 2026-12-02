package mcpauth

import "testing"

// A browser origin is accepted only when it names the request's own
// address, uses a scheme a provider can return to, and stays within the
// rules the callback needs.
func TestCallbackTarget(t *testing.T) {
	t.Run("browser origin", func(t *testing.T) {
		valid := []struct {
			name        string
			origin      string
			requestHost string
			url         string
			kind        string
			secure      bool
		}{
			{"loopback http", "http://127.0.0.1:5173", "127.0.0.1:5173", "http://127.0.0.1:5173/api/mcp/oauth/callback", "native", false},
			{"localhost http", "http://localhost:8080", "localhost:8080", "http://localhost:8080/api/mcp/oauth/callback", "native", false},
			{"ipv6 loopback", "http://[::1]:3000", "[::1]:3000", "http://[::1]:3000/api/mcp/oauth/callback", "native", false},
			{"https public", "https://ava.example.com", "ava.example.com", "https://ava.example.com/api/mcp/oauth/callback", "web", true},
			{"https explicit port", "https://ava.example.com:8443", "ava.example.com:8443", "https://ava.example.com:8443/api/mcp/oauth/callback", "web", true},
			{"https default port elided", "HTTPS://AVA.Example.com:443", "ava.example.com", "https://ava.example.com/api/mcp/oauth/callback", "web", true},
			{"http default port elided", "http://localhost:80", "localhost", "http://localhost/api/mcp/oauth/callback", "native", false},
			{"lan https", "https://192.168.1.5:8443", "192.168.1.5:8443", "https://192.168.1.5:8443/api/mcp/oauth/callback", "web", true},
		}
		for _, tc := range valid {
			t.Run(tc.name, func(t *testing.T) {
				target, err := NewBrowserCallback(tc.origin, tc.requestHost)
				if err != nil {
					t.Fatalf("NewBrowserCallback(%q, %q): %v", tc.origin, tc.requestHost, err)
				}
				if target.CallbackURL() != tc.url || target.ApplicationType() != tc.kind || target.Secure() != tc.secure {
					t.Fatalf("target = %q %q secure=%v, want %q %q secure=%v",
						target.CallbackURL(), target.ApplicationType(), target.Secure(), tc.url, tc.kind, tc.secure)
				}
				if !target.MatchesRequestHost(tc.requestHost) {
					t.Fatalf("target built from %q does not match its own host %q", tc.origin, tc.requestHost)
				}
			})
		}

		reject := []struct {
			name        string
			origin      string
			requestHost string
		}{
			{"trailing slash", "https://ava.example.com/", "ava.example.com"},
			{"path", "https://ava.example.com/ava", "ava.example.com"},
			{"query", "https://ava.example.com?x=1", "ava.example.com"},
			{"empty query", "https://ava.example.com?", "ava.example.com"},
			{"fragment", "https://ava.example.com#cb", "ava.example.com"},
			{"empty fragment", "https://ava.example.com#", "ava.example.com"},
			{"userinfo", "https://user:pw@ava.example.com", "ava.example.com"},
			{"remote http", "http://ava.example.com", "ava.example.com"},
			{"lan http", "http://192.168.1.5:8080", "192.168.1.5:8080"},
			{"null", "null", "ava.example.com"},
			{"empty origin", "", "ava.example.com"},
			{"padded origin", " http://localhost:8080", "localhost:8080"},
			{"scheme only", "https://", "ava.example.com"},
			{"other scheme", "ftp://ava.example.com", "ava.example.com"},
			{"opaque origin", "https:ava.example.com", "ava.example.com"},
			{"control character", "https://ava.example.com\x7f", "ava.example.com"},
			{"alias mismatch", "http://localhost:8080", "127.0.0.1:8080"},
			{"port mismatch", "http://localhost:8080", "localhost:8081"},
			{"missing request port", "http://localhost:8080", "localhost"},
			{"comma joined", "https://a.example.com,https://b.example.com", "a.example.com"},
			{"empty port", "https://ava.example.com:", "ava.example.com"},
			{"port zero", "https://ava.example.com:0", "ava.example.com:0"},
			{"port too high", "https://ava.example.com:65536", "ava.example.com:65536"},
			{"service port", "https://ava.example.com:https", "ava.example.com:https"},
			{"unbalanced bracket", "https://[::1:8080", "ava.example.com"},
			{"empty request host", "http://localhost:8080", ""},
			{"empty request port", "http://localhost:8080", "localhost:"},
			{"nonnumeric request port", "http://localhost:8080", "localhost:abc"},
			{"zero request port", "http://localhost:8080", "localhost:0"},
			{"high request port", "http://localhost:8080", "localhost:65536"},
			{"non-ascii origin host", "https://exa\u212Aple.com", "exakple.com"},
			{"non-ascii request host", "https://example.com", "exa\u212Aple.com"},
			{"comma request host", "http://localhost:8080", "a.example.com,b.example.com"},
			{"path request host", "http://localhost:8080", "localhost:8080/x"},
			{"credentials in request authority", "https://ava.example.com", "user@ava.example.com"},
			{"encoded request authority", "https://ava.example.com", "exa%6dple.com"},
			{"leading-zero origin port", "https://ava.example.com:0443", "ava.example.com:443"},
			{"leading-zero request port", "http://localhost:8080", "localhost:08080"},
			{"unbracketed ipv6", "http://::1:8080", "ava.example.com"},
		}
		for _, tc := range reject {
			t.Run("reject "+tc.name, func(t *testing.T) {
				if target, err := NewBrowserCallback(tc.origin, tc.requestHost); err == nil {
					t.Fatalf("NewBrowserCallback(%q, %q) = %q, want rejection", tc.origin, tc.requestHost, target.CallbackURL())
				}
			})
		}
	})

	t.Run("stored callback url", func(t *testing.T) {
		for raw, want := range map[string]string{
			"https://ava.example.com/api/mcp/oauth/callback":      "https://ava.example.com/api/mcp/oauth/callback",
			"http://127.0.0.1:8080/api/mcp/oauth/callback":        "http://127.0.0.1:8080/api/mcp/oauth/callback",
			"https://ava.example.com:8443/api/mcp/oauth/callback": "https://ava.example.com:8443/api/mcp/oauth/callback",
		} {
			target, err := ParseCallbackURL(raw)
			if err != nil || target.CallbackURL() != want {
				t.Fatalf("ParseCallbackURL(%q) = %q, %v; want %q", raw, target.CallbackURL(), err, want)
			}
		}
		for _, raw := range []string{
			"",
			"https://ava.example.com/other",
			"https://ava.example.com/api/mcp/oauth/callback?x=1",
			"https://ava.example.com/api/mcp/oauth/callback#f",
			"http://ava.example.com/api/mcp/oauth/callback",
			"https://user@ava.example.com/api/mcp/oauth/callback",
			"https://ava.example.com:/api/mcp/oauth/callback",
			"http://localhost:8080/api/mcp/oauth/callback/",
		} {
			if target, err := ParseCallbackURL(raw); err == nil {
				t.Fatalf("ParseCallbackURL(%q) = %q, want rejection", raw, target.CallbackURL())
			}
		}
	})

	t.Run("zero target is not accepted", func(t *testing.T) {
		var zero CallbackTarget
		if zero.CallbackURL() != "" || zero.MatchesRequestHost("ava.example.com") || zero.Secure() {
			t.Fatalf("zero target answered %q %v %v", zero.CallbackURL(), zero.MatchesRequestHost("ava.example.com"), zero.Secure())
		}
		stored, err := ParseCallbackURL("https://ava.example.com/api/mcp/oauth/callback")
		if err != nil {
			t.Fatal(err)
		}
		if stored.MatchesRequestHost("ava.example.com:443") != true ||
			stored.MatchesRequestHost("ava.example.com:8443") != false ||
			stored.MatchesRequestHost("alias.example.com") != false ||
			stored.MatchesRequestHost("") != false {
			t.Fatalf("host matching disagrees with the callback authority %q", stored.CallbackURL())
		}
	})
}
