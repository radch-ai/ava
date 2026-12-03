//go:build !ava_webui

package web

import (
	"errors"
	"testing"
)

// Builds without the UI tag report the missing bundle instead of serving it.
func TestPackedNotPacked(t *testing.T) {
	if _, err := Packed(); !errors.Is(err, ErrNotPacked) {
		t.Fatalf("Packed() error = %v, want ErrNotPacked", err)
	}
}
