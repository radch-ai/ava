package api

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// MaxNameRunes caps a display name: it repeats in the sidebar, in error
// bodies and in every model-facing subagent list.
const MaxNameRunes = 100

// ContainsControlOrInvisible reports a control, format, or line/paragraph
// separator character that would break a single-line model-facing text.
func ContainsControlOrInvisible(text string) bool {
	for _, r := range text {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) ||
			unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return true
		}
	}
	return false
}

// CheckName applies the display-name rule. It returns the name trimmed
// and in NFC, and a message when it breaks the rule — too long, or
// carrying a control, format or line-separator character; "" means the
// name is fine. A blank name comes back empty and without a message; the
// caller names the thing in its own "… name is required". Two names may
// differ only in a way a reader can see: a subagent name is listed to the
// model on one line and must be copied back exactly.
func CheckName(name string) (normalized, problem string) {
	normalized = norm.NFC.String(strings.TrimSpace(name))
	if utf8.RuneCountInString(normalized) > MaxNameRunes {
		return normalized, fmt.Sprintf("Name is limited to %d characters", MaxNameRunes)
	}
	if ContainsControlOrInvisible(normalized) {
		return normalized, "Name cannot contain control or invisible characters"
	}
	return normalized, ""
}

// CheckServerName applies the MCP server name rule: the display-name
// rule, then one line more — at least one ASCII letter or digit, so the
// name always yields a tool prefix (mcp.ServerPrefix). It returns the
// trimmed, NFC name and the message that answers a name breaking the
// rule; "" means the name is fine.
func CheckServerName(raw string) (name, problem string) {
	name, problem = CheckName(raw)
	if name == "" {
		return "", "Server name is required"
	}
	if problem != "" {
		return name, problem
	}
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return name, ""
		}
	}
	return name, "Server name must contain a letter or digit"
}
