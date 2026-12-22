//go:build linux

package memory

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHelperHindsight is not a normal test: the supervisor starts this
// test binary as the runtime executable. It exits immediately when run
// normally and serves a minimal Hindsight API when the supervisor's
// environment reaches it.
func TestHelperHindsight(t *testing.T) {
	token := os.Getenv("HINDSIGHT_API_TENANT_API_KEY")
	if token == "" {
		t.Skip("helper process only")
	}
	if os.Getenv("AVA_SECRETS_MASTER_KEY") != "" || os.Getenv("AVA_UI_TOKEN") != "" {
		t.Fatal("supervisor leaked an ava secret into the runtime environment")
	}
	port := os.Getenv("HINDSIGHT_API_PORT")
	if port == "" {
		t.Fatal("missing HINDSIGHT_API_PORT")
	}

	mux := http.NewServeMux()
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"api_version":"1.3.0","features":{"observations":true,"mcp":false,"worker":true,"bank_config_api":true,"bank_llm_health":true,"file_upload_api":true,"document_export_api":true,"document_import_api":true,"audit_log":false,"llm_trace":false,"store_document_text":true}}`)
	})
	mux.HandleFunc("/v1/default/banks", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"banks":[],"total":0,"limit":0,"offset":0}`)
	})
	// The supervisor kills the process tree; no graceful handler needed.
	_ = http.ListenAndServe("127.0.0.1:"+port, mux)
}

func TestLocalRuntimeLifecycle(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	t.Setenv("AVA_SECRETS_MASTER_KEY", "must-not-leak")
	t.Setenv("AVA_UI_TOKEN", "must-not-leak")

	script := hindsightHelperScript(t)

	p, err := m.startLocal(context.Background(), runtimeSpec{
		entrypoint: script,
		modelURL:   "https://llm.example/v1",
		modelID:    "glm-4.7",
		modelKey:   "sk-runtime-test",
	})
	if err != nil {
		t.Fatalf("start local runtime: %v", err)
	}
	if !p.alive() {
		t.Fatal("runtime exited immediately")
	}
	if _, err := probeHindsight(context.Background(), p.baseURL, p.token); err != nil {
		_ = stopProcess(p, context.Background())
		t.Fatalf("probe started runtime: %v", err)
	}

	// A wrong token must not authenticate against the child.
	if _, err := probeHindsight(context.Background(), p.baseURL, "wrong"); err == nil {
		_ = stopProcess(p, context.Background())
		t.Fatal("runtime accepted a wrong tenant key")
	}

	_ = stopProcess(p, context.Background())
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		t.Fatal("runtime was not reaped")
	}
}

// hindsightHelperScript writes a runtime executable that serves the
// minimal Hindsight API through this test binary's helper test.
func hindsightHelperScript(t *testing.T) string {
	t.Helper()
	bin, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	quoted := strings.ReplaceAll(bin, "'", `'\''`)
	dir := t.TempDir()
	script := filepath.Join(dir, "hindsight-api")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec '"+quoted+"' -test.run=TestHelperHindsight\n"), 0o755); err != nil {
		t.Fatalf("write runtime script: %v", err)
	}
	return script
}

// TestPidIdentityGuard pins the recycle check guarding group sweeps: a
// matching or unknown identity sweeps, a mismatched one never does.
func TestPidIdentityGuard(t *testing.T) {
	self, ok := procStartTime(os.Getpid())
	if !ok {
		t.Skip("no /proc starttime on this platform")
	}
	p := &localProcess{cmd: exec.Command("true"), startTime: self}
	p.cmd.Process = &os.Process{Pid: os.Getpid()}
	if !p.pidIsOurs() {
		t.Error("live process with matching identity was rejected")
	}
	p.startTime = "1"
	if p.pidIsOurs() {
		t.Error("mismatched identity was accepted for a group sweep")
	}
	p.startTime = ""
	if !p.pidIsOurs() {
		t.Error("unknown identity must keep the sweep behavior")
	}
}
