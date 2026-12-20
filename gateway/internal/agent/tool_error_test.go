package agent

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCleanToolErrorPeelsInvokeHarnessFrame(t *testing.T) {
	harnessed := fmt.Errorf(
		"[LocalFunc] failed to invoke tool, toolName=echo_tool, err=%w",
		errors.New("search backend down"))
	require.Equal(t, "search backend down", cleanToolError(harnessed))
}

func TestCleanToolErrorKeepsPlainToolError(t *testing.T) {
	require.Equal(t, "search backend down", cleanToolError(errors.New("search backend down")))
}

// A tool's own wrapping keeps its context: only the adapter's
// [LocalFunc] frame is peeled, never an arbitrary layer.
func TestCleanToolErrorKeepsToolContext(t *testing.T) {
	wrapped := fmt.Errorf("fetch customer record: %w", errors.New("connection reset"))
	require.Equal(t, "fetch customer record: connection reset", cleanToolError(wrapped))
}
