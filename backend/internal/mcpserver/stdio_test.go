//go:build unix

package mcpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcp"
	"github.com/radch-ai/ava/backend/internal/supervisor"
	"github.com/radch-ai/ava/backend/internal/testdb"
	"github.com/radch-ai/ava/backend/internal/vault"
)

// stdioBin is the compiled testdata/mcpserver, built once per test run.
var stdioBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mcpserver-bin-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, "temp dir:", err)
		os.Exit(1)
	}
	stdioBin = filepath.Join(dir, "mcpserver")
	out, err := exec.Command("go", "build", "-o", stdioBin, "github.com/radch-ai/ava/backend/internal/mcp/testdata/mcpserver").CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "build helper: %v\n%s\n", err, out)
		_ = os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func stdioStore(t *testing.T, sqlDB *sql.DB) *vault.Store {
	t.Helper()
	master, err := vault.NewMasterAEAD([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("master AEAD: %v", err)
	}
	store, err := vault.NewStore(sqlDB, master)
	if err != nil {
		t.Fatalf("vault store: %v", err)
	}
	return store
}

// seedStdioRow inserts one enabled stdio row with no destination
// approvals (stdio has none) and the process acknowledgement set.
func seedStdioRow(t *testing.T, sqlDB *sql.DB, id, command string, args ...string) db.McpServer {
	t.Helper()
	testdb.SeedMcpServer(t, sqlDB, id, "", func(params *db.CreateMcpServerParams) {
		params.ID = id
		params.Transport = mcp.TransportStdio
		params.Command = sql.NullString{String: command, Valid: true}
		params.Args = EncodeStrings(args)
		params.AllowPrivateNetwork = 0
		params.AllowPlaintext = 0
		params.ProcessAck = sql.NullString{String: "acknowledged", Valid: true}
	})
	row, err := db.New(sqlDB).GetMcpServer(t.Context(), id)
	if err != nil {
		t.Fatalf("read server %q: %v", id, err)
	}
	return row
}

func newStdioSupervisor(t *testing.T) *supervisor.Manager {
	t.Helper()
	sup := supervisor.New("test", zerolog.Nop())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = sup.Close(ctx)
	})
	return sup
}

func procAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(data)
	if i := strings.LastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
		return s[i+2] != 'Z'
	}
	return true
}

// waitPid waits for the helper's pidfile and returns the pid it names.
func waitPid(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pidfile %s did not name a pid", path)
	return 0
}

// waitNewPid waits until the pidfile names a different live process.
func waitNewPid(t *testing.T, path string, old int, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid != old && procAlive(pid) {
				return pid
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("pidfile %s did not name a replacement for %d", path, old)
	return 0
}

func waitStdioCondition(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
}

func TestStdioServiceRestartsCrashedServer(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := stdioStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	pidfile := filepath.Join(t.TempDir(), "pid")
	row := seedStdioRow(t, sqlDB, "helper", stdioBin, "-pidfile", pidfile)

	if _, err := Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), row); err != nil {
		t.Fatalf("initial discover: %v", err)
	}
	first := waitPid(t, pidfile, 5*time.Second)
	sup := newStdioSupervisor(t)
	sup.Ensure(StdioKey("helper"), NewStdioService("helper", sqlDB, queries, manager, store, zerolog.Nop(), nil))

	if err := syscall.Kill(first, syscall.SIGKILL); err != nil {
		t.Fatalf("kill server: %v", err)
	}
	second := waitNewPid(t, pidfile, first, 15*time.Second)
	waitStdioCondition(t, 15*time.Second, "a live replacement client that answers", func() bool {
		c, ok := manager.Get("helper")
		if !ok || !c.Alive() {
			return false
		}
		inv, ok := c.InvokableByRemote("echo")
		if !ok {
			return false
		}
		out, err := inv.InvokableRun(context.Background(), `{"text":"after restart"}`)
		return err == nil && out == "after restart"
	})
	if !procAlive(second) {
		t.Fatal("replacement server process is not alive")
	}
}

func TestStdioServicePublishesChangedListing(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := stdioStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	pidfile := filepath.Join(t.TempDir(), "pid")
	marker := filepath.Join(t.TempDir(), "late-tool")
	row := seedStdioRow(t, sqlDB, "helper", stdioBin, "-pidfile", pidfile, "-extra-tool-file", marker)

	if _, err := Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), row); err != nil {
		t.Fatalf("initial discover: %v", err)
	}
	c, ok := manager.Get("helper")
	if !ok {
		t.Fatal("no client after initial discover")
	}
	if _, present := c.InvokableByRemote("late"); present {
		t.Fatal("late tool present before its marker existed")
	}
	first := waitPid(t, pidfile, 5*time.Second)
	sup := newStdioSupervisor(t)
	sup.Ensure(StdioKey("helper"), NewStdioService("helper", sqlDB, queries, manager, store, zerolog.Nop(), nil))

	if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
		t.Fatalf("create marker: %v", err)
	}
	if err := syscall.Kill(first, syscall.SIGKILL); err != nil {
		t.Fatalf("kill server: %v", err)
	}
	waitNewPid(t, pidfile, first, 15*time.Second)
	waitStdioCondition(t, 15*time.Second, "the changed listing to reach the client cache", func() bool {
		c, ok := manager.Get("helper")
		if !ok || !c.Alive() {
			return false
		}
		_, present := c.InvokableByRemote("late")
		return present
	})
}

func TestStdioServiceRecoversFailedBootDial(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := stdioStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	dir := t.TempDir()
	marker := filepath.Join(dir, "ready")
	pidfile := filepath.Join(dir, "pid")
	script := filepath.Join(dir, "helper")
	body := fmt.Sprintf("#!/bin/sh\ntest -f %q || { sleep 0.2; exit 1; }\nexec %q \"$@\"\n", marker, stdioBin)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	row := seedStdioRow(t, sqlDB, "helper", script, "-pidfile", pidfile)

	if _, err := Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), row); err == nil {
		t.Fatal("discovery succeeded before the marker existed")
	}
	sup := newStdioSupervisor(t)
	sup.Ensure(StdioKey("helper"), NewStdioService("helper", sqlDB, queries, manager, store, zerolog.Nop(), nil))
	if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
		t.Fatalf("create marker: %v", err)
	}
	waitStdioCondition(t, 15*time.Second, "the recovered client", func() bool {
		c, ok := manager.Get("helper")
		return ok && c.Alive()
	})
}

func TestStdioServiceExecutableNotFoundIsPermanent(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := stdioStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	seedStdioRow(t, sqlDB, "helper", "/nonexistent/mcp-helper")

	svc := NewStdioService("helper", sqlDB, queries, manager, store, zerolog.Nop(), nil)
	inner := svc.discover
	var count atomic.Int32
	svc.discover = func(ctx context.Context, row db.McpServer) ([]mcp.ListedTool, error) {
		count.Add(1)
		return inner(ctx, row)
	}
	sup := newStdioSupervisor(t)
	sup.Ensure(StdioKey("helper"), svc)
	waitStdioCondition(t, 5*time.Second, "the permanent failure to be recorded", func() bool {
		if count.Load() < 1 {
			return false
		}
		row, err := queries.GetMcpServer(t.Context(), "helper")
		return err == nil && row.LastError.Valid
	})
	time.Sleep(1500 * time.Millisecond)
	if got := count.Load(); got != 1 {
		t.Fatalf("permanent failure retried: count = %d, want 1", got)
	}
	sup.Ensure(StdioKey("helper"), svc)
	waitStdioCondition(t, 5*time.Second, "the refreshed re-arm", func() bool { return count.Load() == 2 })
}

func TestSyncEnabledRegistersFailedBootDialOnlyForStdio(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := stdioStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)

	dir := t.TempDir()
	marker := filepath.Join(dir, "ready")
	script := filepath.Join(dir, "helper")
	body := fmt.Sprintf("#!/bin/sh\ntest -f %q || { sleep 0.2; exit 1; }\nexec %q \"$@\"\n", marker, stdioBin)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	enabledPid := filepath.Join(dir, "enabled.pid")
	disabledPid := filepath.Join(dir, "disabled.pid")
	seedStdioRow(t, sqlDB, "enabled", script, "-pidfile", enabledPid)
	seedStdioRow(t, sqlDB, "disabled", script, "-pidfile", disabledPid)
	if _, err := queries.ToggleMcpServerEnabled(t.Context(), db.ToggleMcpServerEnabledParams{Enabled: 0, ID: "disabled"}); err != nil {
		t.Fatalf("disable row: %v", err)
	}
	testdb.SeedMcpServer(t, sqlDB, "http", "http://127.0.0.1:1", func(params *db.CreateMcpServerParams) { params.ID = "http" })

	sup := newStdioSupervisor(t)
	if err := SyncEnabled(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), sup); err != nil {
		t.Fatalf("SyncEnabled: %v", err)
	}
	if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
		t.Fatalf("create marker: %v", err)
	}
	waitStdioCondition(t, 15*time.Second, "the enabled stdio server to come up", func() bool {
		c, ok := manager.Get("enabled")
		return ok && c.Alive()
	})
	if _, err := os.Stat(disabledPid); !os.IsNotExist(err) {
		t.Errorf("disabled row wrote its pidfile (err=%v)", err)
	}
	row, err := queries.GetMcpServer(t.Context(), "http")
	if err != nil {
		t.Fatalf("read http row: %v", err)
	}
	if !row.LastError.Valid {
		t.Error("the HTTP row recorded no diagnostics for its failed boot dial")
	}
}

func TestStdioServiceFollowsReplacedClient(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := stdioStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	pidfile := filepath.Join(t.TempDir(), "pid")
	row := seedStdioRow(t, sqlDB, "helper", stdioBin, "-pidfile", pidfile)

	if _, err := Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), row); err != nil {
		t.Fatalf("initial discover: %v", err)
	}
	svc := NewStdioService("helper", sqlDB, queries, manager, store, zerolog.Nop(), nil)
	inner := svc.discover
	var count atomic.Int32
	svc.discover = func(ctx context.Context, row db.McpServer) ([]mcp.ListedTool, error) {
		count.Add(1)
		return inner(ctx, row)
	}
	sup := newStdioSupervisor(t)
	sup.Ensure(StdioKey("helper"), svc)

	cfg, err := Config(t.Context(), row, store, nil)
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	c2, err := mcp.BoundedDial(t.Context(), cfg)
	if err != nil {
		t.Fatalf("second dial: %v", err)
	}
	manager.Replace(cfg, c2)
	time.Sleep(time.Second)
	if got := count.Load(); got != 0 {
		t.Fatalf("replacing a live client triggered discovery: count = %d, want 0", got)
	}
	if got, ok := manager.Get("helper"); !ok || got != c2 {
		t.Fatalf("Get after Replace = (%v, %v), want c2", got, ok)
	}

	pid := waitPid(t, pidfile, 5*time.Second)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill c2: %v", err)
	}
	waitStdioCondition(t, 15*time.Second, "a rediscovered live client", func() bool {
		c, ok := manager.Get("helper")
		return ok && c != c2 && c.Alive() && count.Load() == 1
	})
}

// TestDiscoverRefusesToDialAStaleRowSnapshot: a server row edited after
// the caller read its snapshot is refused before any dial, so a replaced
// command is never spawned with the freshly unsealed secrets; the next
// pass reads the row fresh and dials it.
func TestDiscoverRefusesToDialAStaleRowSnapshot(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	queries := db.New(sqlDB)
	store, manager := stdioStore(t, sqlDB), mcp.NewManager()
	t.Cleanup(manager.CloseAll)
	dir := t.TempDir()
	stalePid := filepath.Join(dir, "stale.pid")
	freshPid := filepath.Join(dir, "fresh.pid")
	stale := seedStdioRow(t, sqlDB, "helper", stdioBin, "-pidfile", stalePid)

	// An edit lands after the snapshot was read.
	if err := queries.UpdateMcpServer(t.Context(), db.UpdateMcpServerParams{
		Name: stale.Name, Transport: stale.Transport, Command: stale.Command,
		Args:                 EncodeStrings([]string{"-pidfile", freshPid}),
		EnvKeys:              stale.EnvKeys,
		InheritEnv:           stale.InheritEnv,
		ProcessAck:           stale.ProcessAck,
		Url:                  stale.Url,
		HeaderKeys:           stale.HeaderKeys,
		TimeoutMs:            stale.TimeoutMs,
		AllowPrivateNetwork:  stale.AllowPrivateNetwork,
		AllowPlaintext:       stale.AllowPlaintext,
		CatalogName:          stale.CatalogName,
		CatalogTitle:         stale.CatalogTitle,
		CatalogDescription:   stale.CatalogDescription,
		CatalogIconUrl:       stale.CatalogIconUrl,
		CatalogTransports:    stale.CatalogTransports,
		CatalogRepositoryUrl: stale.CatalogRepositoryUrl,
		CatalogWebsiteUrl:    stale.CatalogWebsiteUrl,
		CatalogVersion:       stale.CatalogVersion,
		ID:                   stale.ID,
	}); err != nil {
		t.Fatalf("update row: %v", err)
	}

	_, err := Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), stale)
	if err == nil || !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("Discover(stale snapshot) = %v, want ErrStaleGeneration", err)
	}
	if _, ok := manager.Get("helper"); ok {
		t.Fatal("a client was installed for a stale row snapshot")
	}
	if _, err := os.Stat(stalePid); !os.IsNotExist(err) {
		t.Errorf("the stale snapshot's command was spawned (err=%v)", err)
	}

	// The next pass reads the row fresh and dials it.
	fresh, err := queries.GetMcpServer(t.Context(), "helper")
	if err != nil {
		t.Fatalf("read fresh row: %v", err)
	}
	if _, err := Discover(t.Context(), sqlDB, queries, manager, store, zerolog.Nop(), fresh); err != nil {
		t.Fatalf("Discover(fresh row): %v", err)
	}
	c, ok := manager.Get("helper")
	if !ok {
		t.Fatal("no client installed for the fresh row")
	}
	if args := c.Config().Args; len(args) != 2 || args[1] != freshPid {
		t.Fatalf("dialed args = %v, want the fresh row's -pidfile %s", args, freshPid)
	}
	if _, err := os.Stat(freshPid); err != nil {
		t.Errorf("the fresh row's command was not spawned: %v", err)
	}
}
