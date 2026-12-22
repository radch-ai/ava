package agent

// The projector sizes the recalled block against the request it rides:
// whole facts drop from the end to free headroom, and a block that
// cannot fit at all is omitted.

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

func TestFitMemoryBlock(t *testing.T) {
	block := "<ava_memories>\nLong-term memories recalled for this request.\n" +
		"[user] fact one\n[user] fact two\n[user] fact three\n</ava_memories>"
	input := []*schema.AgenticMessage{schema.UserAgenticMessage("hello")}

	if got := fitMemoryBlock(block, 0, "", nil, input); got != block {
		t.Fatalf("unknown window changed the block: %q", got)
	}

	lines := strings.Split(block, "\n")
	reduced := strings.Join(append(append([]string{}, lines[:len(lines)-2]...), lines[len(lines)-1]), "\n")
	fullTokens := estimateWireTokens("", nil, withMemoryBlock(input, block))
	reducedTokens := estimateWireTokens("", nil, withMemoryBlock(input, reduced))
	if reducedTokens >= fullTokens {
		t.Fatalf("reduction did not shrink the estimate: %d then %d", fullTokens, reducedTokens)
	}

	// A window whose 80% limit fits the reduced block but not the full.
	window := 0
	for w := 1; w < 10_000; w++ {
		limit := w * midLoopCompactThreshold / 100
		if limit >= reducedTokens && limit < fullTokens {
			window = w
			break
		}
	}
	if window == 0 {
		t.Fatal("could not size a window between the full and reduced estimates")
	}
	if got := fitMemoryBlock(block, window, "", nil, input); got != reduced {
		t.Fatalf("shrank to\n%q\nwant\n%q", got, reduced)
	}

	// Nothing fits: the block is omitted rather than overflowing.
	if got := fitMemoryBlock(block, 5, "", nil, input); got != "" {
		t.Fatalf("tiny window = %q, want the block omitted", got)
	}
}
