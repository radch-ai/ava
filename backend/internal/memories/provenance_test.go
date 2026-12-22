package memories

// Provenance rendering and the automatic recall query: both pure, both
// unit-tested without a server.

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRenderFactPrefixesScopeAndDate(t *testing.T) {
	got := RenderFact("user", "2026-12-01T10:00:00Z", "Prefers concise answers.", false)
	want := "[user · 2026-12-01] Prefers concise answers."
	if got != want {
		t.Fatalf("render = %q, want %q", got, want)
	}
}

func TestRenderFactOmitsMissingDateAndMarksUnconsolidated(t *testing.T) {
	if got := RenderFact("agent", "", "Project X uses Redis.", false); got != "[agent] Project X uses Redis." {
		t.Fatalf("render = %q", got)
	}
	if got := RenderFact("agent", "", "Migration untested.", true); got != "[agent · unconsolidated] Migration untested." {
		t.Fatalf("render = %q", got)
	}
}

func TestRenderFactUsesDateOnlyWhenSupplied(t *testing.T) {
	got := RenderFact("user", "2026-12-01", "x", false)
	if got != "[user · 2026-12-01] x" {
		t.Fatalf("render = %q", got)
	}
}

// A fact's interior line breaks never split it: the block's whole-fact
// trimming counts lines, so each fact must render as exactly one.
func TestRenderFactFlattensInteriorNewlines(t *testing.T) {
	got := RenderFact("agent", "", "line one\nline two\r\nline three", false)
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("render = %q, want a single line", got)
	}
	if want := "[agent] line one line two line three"; got != want {
		t.Fatalf("render = %q, want %q", got, want)
	}
	if got := RenderFact("user", "", "  spaced  ", false); got != "[user]   spaced  " {
		t.Fatalf("render = %q, want non-newline whitespace preserved", got)
	}
}

func TestBuildRecallQueryIncludesPromptAndStaysBounded(t *testing.T) {
	recent := []TurnMessage{
		{Role: "user", Text: "earlier question"},
		{Role: "assistant", Text: "earlier answer"},
	}
	got := BuildRecallQuery("current prompt", recent)
	if !strings.Contains(got, "current prompt") {
		t.Fatalf("query %q lost the current prompt", got)
	}
	if !strings.Contains(got, "earlier answer") {
		t.Fatalf("query %q lost recent context", got)
	}
	if len(got) > 800 {
		t.Fatalf("query is %d chars, want at most 800", len(got))
	}

	long := strings.Repeat("x", 2000)
	if got := BuildRecallQuery(long, nil); len(got) > 800 {
		t.Fatalf("long prompt query is %d chars, want at most 800", len(got))
	}
}

func TestBuildRecallQueryDropsOldestContextFirst(t *testing.T) {
	recent := []TurnMessage{
		{Role: "user", Text: strings.Repeat("a", 400)},
		{Role: "assistant", Text: strings.Repeat("b", 400)},
	}
	got := BuildRecallQuery("prompt", recent)
	if strings.Contains(got, strings.Repeat("a", 400)) {
		t.Fatalf("query kept the oldest context when it did not fit")
	}
	if !strings.Contains(got, "prompt") {
		t.Fatalf("query lost the prompt")
	}
}

// The recall query limit counts Unicode characters: a multi-byte prompt
// is shortened at a character boundary, never split into invalid UTF-8.
func TestBuildRecallQueryRuneSafe(t *testing.T) {
	got := BuildRecallQuery(strings.Repeat("界", 900), nil)
	if !utf8.ValidString(got) {
		t.Fatal("query is not valid UTF-8")
	}
	if n := utf8.RuneCountInString(got); n != RecallQueryLimit {
		t.Fatalf("query = %d runes, want exactly %d", n, RecallQueryLimit)
	}

	// A tight prompt leaves room for recent context in characters too.
	got = BuildRecallQuery("short prompt", []TurnMessage{
		{Role: "user", Text: strings.Repeat("界", 700)},
	})
	if !utf8.ValidString(got) {
		t.Fatal("query is not valid UTF-8")
	}
	if n := utf8.RuneCountInString(got); n > RecallQueryLimit {
		t.Fatalf("query = %d runes, over the %d limit", n, RecallQueryLimit)
	}
}
