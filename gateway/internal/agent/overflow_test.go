package agent

import (
	"errors"
	"testing"
)

func TestIsContextOverflow(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"context length", errors.New("maximum context length exceeded"), true},
		{"context window, upper-case", errors.New("Input Exceeds The Context Window"), true},
		{"too many tokens", errors.New("too many tokens in request"), true},
		{"prompt too long", errors.New("prompt is too long: 210123 tokens"), true},
		{"input length", errors.New("input length and `max_tokens` exceed context limit"), true},
		{"bad key", errors.New("401 incorrect API key provided"), false},
		{"unreachable", errors.New("connection refused"), false},
	} {
		if got := IsContextOverflow(tc.err); got != tc.want {
			t.Errorf("%s: IsContextOverflow(%v) = %t, want %t", tc.name, tc.err, got, tc.want)
		}
	}
}
