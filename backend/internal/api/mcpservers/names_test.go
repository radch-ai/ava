package mcpservers

// Identity-rule unit tests: name validation and id derivation edges the
// endpoint tests don't reach directly (trim, multi-word, case).

import "testing"

func TestValidServerName(t *testing.T) {
	valid := []string{"Research", "Research Bot", "A", "Bob 2 Shoes", " Bob "} // trimmed first
	for _, name := range valid {
		if !validServerName(name) {
			t.Errorf("validServerName(%q) = false, want true", name)
		}
	}
	invalid := []string{"", "A  B", "Bob-1", "_x", "Bob!", "Bot."}
	for _, name := range invalid {
		if validServerName(name) {
			t.Errorf("validServerName(%q) = true, want false", name)
		}
	}
}

func TestServerSlug(t *testing.T) {
	cases := map[string]string{
		"Research":     "research",
		"Research Bot": "research-bot",
		" Bob ":        "bob", // trimmed before deriving
	}
	for name, want := range cases {
		if got := serverSlug(name); got != want {
			t.Errorf("serverSlug(%q) = %q, want %q", name, got, want)
		}
	}
}
