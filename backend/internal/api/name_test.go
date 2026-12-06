package api

import (
	"strings"
	"testing"
)

func TestCheckName(t *testing.T) {
	for _, tc := range []struct {
		name      string
		input     string
		normalize string // "" = expect the input spelling unchanged
		problem   string
	}{
		{name: "plain", input: "Research Bot"},
		{name: "punctuation and emoji", input: "Ava 😀 (beta)!"},
		{name: "accented", input: "Éclair"},
		{name: "exactly max runes", input: strings.Repeat("a", MaxNameRunes)},
		{name: "too long", input: strings.Repeat("a", MaxNameRunes+1),
			problem: "Name is limited to 100 characters"},
		{name: "newline", input: "A\nB",
			problem: "Name cannot contain control or invisible characters"},
		{name: "tab", input: "A\tB",
			problem: "Name cannot contain control or invisible characters"},
		{name: "nul", input: "Ava\u0000x",
			problem: "Name cannot contain control or invisible characters"},
		{name: "zero width", input: "Ava\u200B",
			problem: "Name cannot contain control or invisible characters"},
		{name: "bom", input: "Ava\uFEFF",
			problem: "Name cannot contain control or invisible characters"},
		{name: "bidi override", input: "Ava\u202E",
			problem: "Name cannot contain control or invisible characters"},
		{name: "line separator", input: "A\u2028B",
			problem: "Name cannot contain control or invisible characters"},
		{name: "decomposed accent", input: "Cafe\u0301", normalize: "Café"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			normalized, problem := CheckName(tc.input)
			if problem != tc.problem {
				t.Fatalf("problem = %q, want %q", problem, tc.problem)
			}
			want := tc.input
			if tc.normalize != "" {
				want = tc.normalize
			}
			if normalized != want {
				t.Errorf("normalized = %q, want %q", normalized, want)
			}
		})
	}
}
