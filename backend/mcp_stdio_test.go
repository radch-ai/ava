//go:build unix

package backend_test

// Shutdown ordering for supervised MCP stdio servers: the watcher units
// stop before the client manager closes, so a watcher that sees its
// client die cannot respawn the server CloseTools just killed.

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend"
	"github.com/radch-ai/ava/backend/internal/db"
	"github.com/radch-ai/ava/backend/internal/mcpserver"
	"github.com/radch-ai/ava/backend/internal/testdb"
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

// waitPidFileTest waits for the helper's pidfile and returns the pid.
func waitPidFileTest(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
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

// pidGoneTest treats zombies as gone: a killed process not yet reaped
// holds no resources.
func pidGoneTest(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return true
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(data)
	if i := strings.LastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
		return s[i+2] == 'Z'
	}
	return false
}

func waitGoneTest(t *testing.T, pid int, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pidGoneTest(pid) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return pidGoneTest(pid)
}

func TestMcpShutdownStopsStdioServersWithoutRespawn(t *testing.T) {
	sqlDB := testdb.Open(t, true)
	pidfile := filepath.Join(t.TempDir(), "pid")
	testdb.SeedMcpServer(t, sqlDB, "helper", "", func(params *db.CreateMcpServerParams) {
		params.Transport = "stdio"
		params.Command = sql.NullString{String: stdioBin, Valid: true}
		params.Args = mcpserver.EncodeStrings([]string{"-pidfile", pidfile})
		params.AllowPrivateNetwork = 0
		params.AllowPlaintext = 0
		params.ProcessAck = sql.NullString{String: "acknowledged", Valid: true}
	})
	_, _, svc, err := backend.New(sqlDB, zerolog.Nop(), testMasterKey, backend.DefaultToolLimits(), "", nil, backend.OAuthConfig{}, "")
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	pid := waitPidFileTest(t, pidfile)

	// The pidfile goes before CloseTools: a watcher that respawned its
	// server would have the new child recreate it, so "absent after
	// CloseTools" proves no respawn happened, not merely that the file
	// was deleted afterwards.
	if err := os.Remove(pidfile); err != nil {
		t.Fatalf("remove pidfile: %v", err)
	}
	svc.CloseTools()
	if !waitGoneTest(t, pid, 10*time.Second) {
		t.Fatalf("stdio server %d survived CloseTools", pid)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(pidfile); !os.IsNotExist(err) {
		t.Fatalf("a stdio server was respawned after CloseTools (err=%v)", err)
	}
}
