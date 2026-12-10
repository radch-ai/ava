package mcp

import (
	"strings"
	"testing"
)

func TestToolName(t *testing.T) {
	for _, tc := range []struct{ prefix, remote, want string }{
		{"GitHub_MCP", "create_issue", "GitHub_MCP__create_issue"},
		{"GitHub_MCP", "list.issues", "GitHub_MCP__list_issues"},          // a run collapses to one _
		{"R_sum", "read", "R_sum__read"},                                  // case kept
		{"P", "///", "P__"},                                               // empty tool part stays empty
		{"P", "foo__bar", "P__foo_bar"},                                   // _ runs collapse in the tool part
		{"P", "-dash-", "P__-dash-"},                                      // - kept; only _ is trimmed at ends
		{"P", strings.Repeat("y", 200), "P__" + strings.Repeat("y", 125)}, // 128-1-2
		{"GitHub_MCP", strings.Repeat("tool-", 40),
			"GitHub_MCP__" + strings.Repeat("tool-", 23) + "t"}, // 128-10-2 = 116
		{strings.Repeat("a", 32), strings.Repeat("b", 200),
			strings.Repeat("a", 32) + "__" + strings.Repeat("b", 94)}, // 128-32-2
	} {
		if got := ToolName(tc.prefix, tc.remote); got != tc.want {
			t.Errorf("ToolName(%q, %q) = %q, want %q", tc.prefix, tc.remote, got, tc.want)
		}
	}
}
