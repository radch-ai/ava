package agent

import (
	"strings"
	"testing"

	"github.com/radch-ai/ava/backend"
)

// The section's wire text is pinned exactly: one header, one sentence,
// then one entry per server with its prefix and indented instructions.
func TestMcpServersSectionExactText(t *testing.T) {
	section := McpServersSection([]backend.RunServer{{
		ID: "s1", Name: "GitHub MCP", Prefix: "GitHub_MCP",
		Instructions: "line one\nline two",
	}})
	want := "## Attached MCP Servers\n\n" +
		"Tools from a server are named with the server's prefix, then the tool's own name.\n\n" +
		"- GitHub MCP, prefix `GitHub_MCP__`\n  line one\n  line two"
	if section != want {
		t.Fatalf("section = %q\nwant %q", section, want)
	}
}

// A server without instructions keeps its name-and-prefix line only;
// no servers means no section at all.
func TestMcpServersSectionWithoutInstructions(t *testing.T) {
	section := McpServersSection([]backend.RunServer{{Name: "Notes", Prefix: "Notes"}})
	if !strings.Contains(section, "- Notes, prefix `Notes__`") {
		t.Fatalf("section = %q", section)
	}
	if strings.Contains(section, "Notes__`\n ") {
		t.Fatalf("empty instructions emitted an indented line: %q", section)
	}
	if got := McpServersSection(nil); got != "" {
		t.Fatalf("no servers rendered %q", got)
	}
}

// Two servers are separated by one blank line.
func TestMcpServersSectionJoinsServers(t *testing.T) {
	section := McpServersSection([]backend.RunServer{
		{Name: "GitHub MCP", Prefix: "GitHub_MCP", Instructions: "gh"},
		{Name: "Notes", Prefix: "Notes", Instructions: "nt"},
	})
	if !strings.Contains(section, "  gh\n\n- Notes, prefix `Notes__`\n  nt") {
		t.Fatalf("section = %q", section)
	}
}

// Instructions are cut at 4,096 code points, with the marker on its own
// indented line; exactly 4,096 carries no marker.
func TestMcpServersSectionCut(t *testing.T) {
	section := McpServersSection([]backend.RunServer{{
		Name: "Chatty", Prefix: "Chatty", Instructions: strings.Repeat("é", 4100),
	}})
	if !strings.Contains(section, strings.Repeat("é", 4096)+
		"\n  …[truncated: server instructions exceed 4096 characters]") {
		t.Fatalf("cut section = %q", section)
	}
	if strings.Contains(section, strings.Repeat("é", 4097)) {
		t.Fatal("a code point past the cut survived")
	}

	exact := McpServersSection([]backend.RunServer{{
		Name: "Exact", Prefix: "Exact", Instructions: strings.Repeat("é", 4096),
	}})
	if strings.Contains(exact, "truncated") || !strings.Contains(exact, strings.Repeat("é", 4096)) {
		t.Fatalf("exact-length section = %q", exact)
	}
}

func TestAppendMcpServers(t *testing.T) {
	servers := []backend.RunServer{{Name: "GitHub MCP", Prefix: "GitHub_MCP"}}
	section := McpServersSection(servers)
	if got := appendMcpServers("", servers); got != section {
		t.Fatalf("empty instruction = %q, want the bare section", got)
	}
	if got := appendMcpServers("persona", servers); got != "persona\n\n"+section {
		t.Fatalf("append = %q", got)
	}
	if got := appendMcpServers("persona", nil); got != "persona" {
		t.Fatalf("no servers changed the instruction: %q", got)
	}
}
