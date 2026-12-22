//go:build linux

package memory

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveEntrypointRefusesMissingWithoutPermission(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	missing := filepath.Join(t.TempDir(), "hindsight")

	if _, err := m.resolveEntrypoint(context.Background(), missing, false); err == nil {
		t.Fatal("missing runtime resolved without install permission")
	}
}

func TestResolveEntrypointRefusesUnrelatedNonEmptyDirectory(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "unrelated.txt"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed dir: %v", err)
	}

	if _, err := m.resolveEntrypoint(context.Background(), root, true); err == nil {
		t.Fatal("non-empty unrelated directory accepted for installation")
	}
}

func TestResolveEntrypointRecognizesUserVenv(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	exe := filepath.Join(root, "bin", "hindsight-api")
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write exe: %v", err)
	}

	got, err := m.resolveEntrypoint(context.Background(), root, false)
	if err != nil {
		t.Fatalf("resolve user venv: %v", err)
	}
	if got != exe {
		t.Errorf("entrypoint = %q, want %q", got, exe)
	}
	if m.owned(root) {
		t.Error("a user venv was treated as an ava-owned installation")
	}
}

func TestReceiptEstablishesOwnership(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	exe := filepath.Join(root, "bin", "hindsight-api")
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write exe: %v", err)
	}

	if m.owned(root) {
		t.Fatal("ownership before a receipt")
	}
	if err := m.writeReceipt(receipt{
		Path: canonical(root), Entrypoint: exe, Version: "1.3.0", Recipe: receiptRecipeVersion,
	}); err != nil {
		t.Fatalf("write receipt: %v", err)
	}
	if !m.owned(root) {
		t.Fatal("receipt did not establish ownership")
	}
	got, err := m.resolveEntrypoint(context.Background(), root, false)
	if err != nil {
		t.Fatalf("resolve owned root: %v", err)
	}
	if got != exe {
		t.Errorf("entrypoint = %q, want %q", got, exe)
	}

	if err := os.Remove(exe); err != nil {
		t.Fatalf("remove entrypoint: %v", err)
	}
	if m.owned(root) {
		t.Error("ownership survived a missing entrypoint")
	}
}

func TestReceiptBelongsToItsPath(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	root := t.TempDir()
	exe := filepath.Join(root, "hindsight-api")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write exe: %v", err)
	}
	if err := m.writeReceipt(receipt{
		Path: canonical(root), Entrypoint: exe, Version: "1.3.0", Recipe: receiptRecipeVersion,
	}); err != nil {
		t.Fatalf("write receipt: %v", err)
	}

	other := t.TempDir()
	if m.owned(other) {
		t.Error("another directory was treated as owned")
	}
}

func TestDefaultRuntimePathNeedsDataDir(t *testing.T) {
	m, _ := newTestManager(t, "")
	if got := m.DefaultRuntimePath(); got != "" {
		t.Errorf("default path = %q, want empty without a data dir", got)
	}
}
