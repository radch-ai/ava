package utils

import (
	"math"
	"strings"
	"testing"
)

// The estimator approximates English prose at roughly one token per
// word; budgets built on it assume that order.
func TestEstimateTokens(t *testing.T) {
	if got := EstimateTokens(""); got != 0 {
		t.Fatalf("empty text = %d tokens, want 0", got)
	}

	words := 90
	text := strings.Repeat("the quick brown fox jumps over the lazy dog ", 10)
	got := EstimateTokens(text)
	ratio := float64(got) / float64(words)
	if math.Abs(ratio-1.3) > 0.5 {
		t.Fatalf("tokens/word = %.2f for plain English, want ≈1.3 (got %d tokens for %d words)", ratio, got, words)
	}

	if grew := EstimateTokens(text + text); grew <= got {
		t.Fatalf("estimator did not grow with text: %d then %d", got, grew)
	}
}
