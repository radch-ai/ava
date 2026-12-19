package security

import (
	"testing"
	"unicode/utf8"
)

func TestTruncateUTF8(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"shorter than bound", "abc", 8, "abc"},
		{"exact bound", "abcd", 4, "abcd"},
		{"zero bound", "abc", 0, ""},
		{"ends on a boundary", "aé", 3, "aé"},
		{"cuts a two-byte rune", "aé", 2, "a"},
		{"cuts a three-byte rune", "a€", 3, "a"},
		{"cuts a four-byte rune", "a😀", 4, "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := TruncateUTF8(tc.in, tc.n)
			if got != tc.want || !utf8.ValidString(got) {
				t.Fatalf("TruncateUTF8(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
		})
	}
}
