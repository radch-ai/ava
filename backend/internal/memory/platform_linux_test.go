//go:build linux

package memory

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/supervisor"
)

func TestLocalRuntimeRefusalsOffLinux(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.localSupported = false
	ctx := context.Background()
	draft := apitypes.PutMemoryRequest{
		Mode:  apitypes.MemoryModeLocal,
		Local: apitypes.PutMemoryLocal{RuntimePath: "/x"},
	}

	if _, err := m.Save(ctx, draft); err == nil || !IsStateError(err) || err.Error() != errLocalUnsupported.Error() {
		t.Fatalf("Save(local) = %v, want %v", err, errLocalUnsupported)
	}
	if _, err := m.CheckUpdates(ctx); err == nil || !IsStateError(err) || err.Error() != errLocalUnsupported.Error() {
		t.Fatalf("CheckUpdates = %v, want %v", err, errLocalUnsupported)
	}
	if _, err := m.ApplyUpdate(ctx); err == nil || !IsStateError(err) || err.Error() != errLocalUnsupported.Error() {
		t.Fatalf("ApplyUpdate = %v, want %v", err, errLocalUnsupported)
	}
	res := m.Test(ctx, draft)
	if res.OK || res.Message != errLocalUnsupported.Error() {
		t.Fatalf("Test(local) = %+v, want OK false with %q", res, errLocalUnsupported.Error())
	}
	if _, err := os.Stat(m.stateDirPath()); !os.IsNotExist(err) {
		t.Errorf("state directory was touched by a refused local request (err=%v)", err)
	}
	if m.stateLock != nil || m.proc != nil {
		t.Errorf("refused local request held resources: stateLock=%v proc=%v", m.stateLock, m.proc)
	}
}

func TestStartRefusalLogsOnce(t *testing.T) {
	m, _ := newTestManager(t, t.TempDir())
	m.localSupported = false
	buf := &logBuffer{}
	m.log = zerolog.New(buf)
	sup := supervisor.New("t", zerolog.New(buf))
	m.sup = sup
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = sup.Close(ctx)
	})
	m.Start(context.Background())
	time.Sleep(500 * time.Millisecond)
	text := buf.String()
	if got := strings.Count(text, "only supported on Linux"); got != 1 {
		t.Errorf("refusal logged %d times, want 1:\n%s", got, text)
	}
	if got := strings.Count(text, "stopped permanently"); got != 1 {
		t.Errorf("permanent stop logged %d times, want 1:\n%s", got, text)
	}
}
