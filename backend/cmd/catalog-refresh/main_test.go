package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunRequiresPaths(t *testing.T) {
	var stderr bytes.Buffer
	if code := run(nil, &stderr); code != 2 || !strings.Contains(stderr.String(), "-manifest and -output are required") {
		t.Fatalf("run(nil) = %d, %q", code, stderr.String())
	}
}

func TestRunReportsUnreadableManifest(t *testing.T) {
	var stderr bytes.Buffer
	missing := filepath.Join(t.TempDir(), "does-not-exist.json")
	code := run([]string{"-manifest", missing, "-output", filepath.Join(t.TempDir(), "out.json")}, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), missing) {
		t.Fatalf("run = %d, %q", code, stderr.String())
	}
}
