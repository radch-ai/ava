// Dispatch tests for the command tree. Untagged only: under ava_webui the web
// command carries a real build and boots the server instead of returning
// ErrNotPacked.
//go:build !ava_webui

package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/ui/web"
)

// runArgs executes the command tree with args and captured output.
func runArgs(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := newRootCmd(zerolog.Nop())
	// Non-nil even when empty: cobra falls back to os.Args[1:] on nil.
	cmd.SetArgs(append([]string{}, args...))
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	err = cmd.Execute()
	return out.String(), errOut.String(), err
}

func TestRootCmd(t *testing.T) {
	t.Run("no command is an error", func(t *testing.T) {
		stdout, stderr, err := runArgs(t)
		if err == nil || !strings.Contains(err.Error(), "ava requires a command") {
			t.Fatalf("err = %v, want ava requires a command", err)
		}
		// Cobra writes the error line to ErrOrStderr and the usage block
		// through the command's output writer (SetOut here; stderr in the
		// real binary).
		if !strings.Contains(stderr, "Error: ava requires a command") {
			t.Errorf("stderr lacks the error line:\n%s", stderr)
		}
		if !strings.Contains(stdout, "Usage:") {
			t.Errorf("stdout lacks usage:\n%s", stdout)
		}
	})

	t.Run("help lists the commands", func(t *testing.T) {
		out, _, err := runArgs(t, "--help")
		if err != nil {
			t.Fatalf("--help: %v", err)
		}
		for _, want := range []string{"Usage:", "\n  serve ", "\n  web ", "\n  rotate-master ", "\n  rotate-keys "} {
			if !strings.Contains(out, want) {
				t.Errorf("help output lacks %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "completion") {
			t.Errorf("help output offers the completion command:\n%s", out)
		}
	})

	t.Run("unknown command", func(t *testing.T) {
		_, _, err := runArgs(t, "bogus")
		if err == nil || !strings.Contains(err.Error(), `unknown command "bogus" for "ava"`) {
			t.Fatalf("err = %v, want unknown command", err)
		}
	})

	t.Run("subcommands take no arguments", func(t *testing.T) {
		_, _, err := runArgs(t, "serve", "extra")
		if err == nil || !strings.Contains(err.Error(), `unknown command "extra" for "ava serve"`) {
			t.Fatalf("err = %v, want unknown command extra", err)
		}
	})

	t.Run("unknown flag", func(t *testing.T) {
		_, _, err := runArgs(t, "serve", "--typo")
		if err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Fatalf("err = %v, want unknown flag", err)
		}
	})

	t.Run("web requires a packed build", func(t *testing.T) {
		// This test file is untagged: the binary carries the nil stub.
		_, _, err := runArgs(t, "web")
		if !errors.Is(err, web.ErrNotPacked) {
			t.Fatalf("err = %v, want ErrNotPacked", err)
		}
	})
}
