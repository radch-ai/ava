package memories

// A stopped local runtime is unavailable, not Off: the tools stay
// advertised while every live memory call is skipped.

import (
	"context"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/memory"
)

func TestStatusLocalDownIsEnabledNotReady(t *testing.T) {
	svc := NewService(nil, func(context.Context) (string, string, apitypes.MemoryMode, error) {
		return "", "", apitypes.MemoryModeLocal, memory.ErrRuntimeUnavailable
	}, zerolog.Nop())
	enabled, ready := svc.Status(context.Background())
	if !enabled || ready {
		t.Fatalf("status = enabled %v, ready %v; want true/false", enabled, ready)
	}
}
