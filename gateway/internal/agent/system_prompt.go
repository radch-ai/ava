package agent

import (
	"strings"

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
