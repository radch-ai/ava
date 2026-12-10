package agent

import (
	"strings"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/apitypes"
)

// toolCallNoticesSection closes every run's system prompt. It is Ava's
// text, not the agent's: no agent setting can remove it.
const toolCallNoticesSection = `## Tool call notices
A tool result that starts with "[tool call:" is Ava's record of the call, not the tool's answer.
"not run": Ava stopped the call, so the tool never ran. "Reason:" says why.
"outcome unknown": the call ended before any result existed, so the tool may or may not have run.
"result unavailable": the tool was called, but Ava could not deliver its result.
If the action may already have happened, verify what happened before attempting it again. If you can't verify, don't repeat it.`

// BuildSystemPrompt renders an agent's config as a run's system
// prompt: the soul under one header (personality before identity —
// the type is one unit), operating instructions, user information,
// and tool guidance, each under its header, then the tool call notices
// section. Empty sections are skipped; an empty config builds the
// notices section alone.
func BuildSystemPrompt(cfg *apitypes.AgentConfig) string {
	var sections []string
	if cfg != nil {
		if cfg.Soul != nil {
			var parts []string
			for _, part := range []string{cfg.Soul.Personality, cfg.Soul.Identity} {
				if part != "" {
					parts = append(parts, part)
				}
			}
			if len(parts) > 0 {
				sections = append(sections, "## Soul\n\n"+strings.Join(parts, "\n\n"))
			}
		}
		if v := ptrText(cfg.OperatingInstructions); v != "" {
			sections = append(sections, "## Operating Instructions\n\n"+v)
		}
		if v := ptrText(cfg.UserContext); v != "" {
			sections = append(sections, "## User Information\n\n"+v)
		}
		if v := ptrText(cfg.ToolsContext); v != "" {
			sections = append(sections, "## Tool Guidance\n\n"+v)
		}
	}
	return strings.Join(append(sections, toolCallNoticesSection), "\n\n")
}

// ptrText reads a patch-shaped pointer; nil reads as empty.
func ptrText(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// mcpInstructionsCut is the per-server ceiling on prompt instructions:
// past this many code points the text is cut and marked, so one chatty
// server cannot crowd out the rest of the prompt.
const mcpInstructionsCut = 4096

// McpServersSection renders the run's MCP servers as one prompt
// section: each server's stored name, the prefix its tools carry, and
// the instructions it published at discovery — cut at
// mcpInstructionsCut code points. No servers, no section.
func McpServersSection(servers []backend.RunServer) string {
	if len(servers) == 0 {
		return ""
	}
	entries := make([]string, 0, len(servers))
	for _, srv := range servers {
		entry := "- " + srv.Name + ", prefix `" + srv.Prefix + "__`"
		text, cut := cutInstructions(srv.Instructions)
		if text != "" {
			for _, line := range strings.Split(text, "\n") {
				entry += "\n  " + line
			}
			if cut {
				entry += "\n  …[truncated: server instructions exceed 4096 characters]"
			}
		}
		entries = append(entries, entry)
	}
	return "## Attached MCP Servers\n\n" +
		"Tools from a server are named with the server's prefix, then the tool's own name.\n\n" +
		strings.Join(entries, "\n\n")
}

// cutInstructions applies the per-server ceiling: the first
// mcpInstructionsCut code points, with cut set when anything followed.
func cutInstructions(text string) (string, bool) {
	runes := []rune(text)
	if len(runes) <= mcpInstructionsCut {
		return text, false
	}
	return string(runes[:mcpInstructionsCut]), true
}

// appendMcpServers adds the section to a run's instruction, after a
// blank line; no servers leave the instruction untouched.
func appendMcpServers(instruction string, servers []backend.RunServer) string {
	section := McpServersSection(servers)
	if section == "" {
		return instruction
	}
	if instruction == "" {
		return section
	}
	return instruction + "\n\n" + section
}
