package memories

// Provenance formatting for recalled facts and the bounded query the
// automatic path sends. Both are pure: no DB, no HTTP.

import (
	"strings"
	"unicode/utf8"
)

// RenderFact renders one recalled fact with its per-fact prefix.
// Scope is always present; a date appears only when Hindsight supplied
// a source timestamp; unconsolidated marks raw facts that no
// observation covers yet. Fact text is flattened to a single line: the
// block's framing and its whole-fact trimming both count lines, so an
// interior newline must never split one fact into two.
func RenderFact(scope, date, text string, unconsolidated bool) string {
	var b strings.Builder
	b.WriteString("[")
	b.WriteString(scope)
	if day := factDate(date); day != "" {
		b.WriteString(" · ")
		b.WriteString(day)
	}
	if unconsolidated {
		b.WriteString(" · unconsolidated")
	}
	b.WriteString("] ")
	b.WriteString(singleLine(text))
	return b.String()
}

// singleLine flattens line breaks to spaces without touching any other
// whitespace, so a multi-line fact renders as exactly one line.
func singleLine(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	return strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ").Replace(s)
}

// factDate reduces an ISO timestamp to its calendar day, and passes a
// bare date through. Anything else is omitted rather than guessed.
func factDate(iso string) string {
	iso = strings.TrimSpace(iso)
	if iso == "" {
		return ""
	}
	if i := strings.IndexByte(iso, 'T'); i > 0 {
		iso = iso[:i]
	}
	if len(iso) != 10 || iso[4] != '-' || iso[7] != '-' {
		return ""
	}
	return iso
}

// RecallQueryLimit bounds the automatic query in characters, following
// the upstream integration default rather than the server's much larger
// token cap.
const RecallQueryLimit = 800

// BuildRecallQuery composes the automatic recall query from the current
// input plus a small recent user/assistant window. The limit counts
// Unicode characters, not bytes or tokens; the current prompt always
// comes first, shortened at a character boundary when it alone exceeds
// the limit, and recent lines fill only the remaining space newest
// first so the oldest context is the first to go.
func BuildRecallQuery(prompt string, recent []TurnMessage) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return ""
	}
	promptLine := []rune("prompt: " + prompt)
	if len(promptLine) > RecallQueryLimit {
		promptLine = promptLine[:RecallQueryLimit]
	}
	lines := []string{string(promptLine)}
	used := len(promptLine)
	for i := len(recent) - 1; i >= 0; i-- {
		m := recent[i]
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		text := strings.TrimSpace(m.Text)
		if text == "" {
			continue
		}
		line := m.Role + ": " + text
		cost := utf8.RuneCountInString(line)
		if used+1+cost > RecallQueryLimit {
			continue
		}
		lines = append(lines, line)
		used += 1 + cost
	}
	return strings.Join(lines, "\n")
}
