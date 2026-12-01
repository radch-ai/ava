package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
)

// receiptRecipeVersion identifies this installation layout. A receipt
// written by an older recipe is not treated as an ava-owned runtime.
const receiptRecipeVersion = 1

// receipt records a completed ava installation. It is the only proof
// of ownership: a directory name or the presence of files is not.
type receipt struct {
	Path       string `json:"path"`
	Entrypoint string `json:"entrypoint"`
	Version    string `json:"version"`
	Python     string `json:"python,omitempty"`
	Recipe     int    `json:"recipe"`
}

func defaultRuntimePath(dataDir string) string {
	return filepath.Join(dataDir, "runtimes", "hindsight")
}

// canonical makes a path absolute and clean without requiring it to
// exist. Symlinks are not resolved: ownership is tied to the exact
// configured location.
func canonical(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Clean(abs)
}

// owned reports whether the saved path carries a valid ava receipt.
func (m *Manager) owned(rawPath string) bool {
	if rawPath == "" || m.dataDir == "" {
		return false
	}
	r, err := m.readReceipt(canonical(rawPath))
	return err == nil && r != nil
}

func (m *Manager) receiptFile(root string) string {
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(m.dataDir, "memory", "receipts", hex.EncodeToString(sum[:8])+".json")
}

// readReceipt returns nil when no receipt exists. A malformed or stale
// receipt is an error, never silently "not owned": the caller may have
// to explain a broken installation.
func (m *Manager) readReceipt(root string) (*receipt, error) {
	r, err := m.readReceiptRecord(root)
	if err != nil || r == nil {
		return nil, err
	}
	if !executableFile(r.Entrypoint) {
		return nil, errors.New("runtime receipt points at a missing executable")
	}
	return r, nil
}

// readReceiptRecord validates everything except the entrypoint's
// existence — the check a resume-after-interruption needs.
func (m *Manager) readReceiptRecord(root string) (*receipt, error) {
	if m.dataDir == "" {
		return nil, nil
	}
	data, err := os.ReadFile(m.receiptFile(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read runtime receipt: %w", err)
	}
	var r receipt
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("parse runtime receipt: %w", err)
	}
	if r.Recipe != receiptRecipeVersion {
		return nil, fmt.Errorf("runtime receipt uses recipe %d; this ava expects %d", r.Recipe, receiptRecipeVersion)
	}
	if canonical(r.Path) != root {
		return nil, errors.New("runtime receipt belongs to a different path")
	}
	if !isDottedVersion(r.Version) {
		return nil, errors.New("runtime receipt names an unrecognized version")
	}
	return &r, nil
}

func (m *Manager) writeReceipt(r receipt) error {
	if m.dataDir == "" {
		return errors.New("ava data directory is not configured")
	}
	path := m.receiptFile(r.Path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create receipt directory: %w", err)
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encode runtime receipt: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".receipt-*")
	if err != nil {
		return fmt.Errorf("create receipt: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write receipt: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync receipt: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close receipt: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("publish receipt: %w", err)
	}
	return nil
}

// provisioningMarker is dropped inside a root before the first byte of
// an installation lands and removed once its receipt exists. It is the
// only thing that distinguishes ava's own interrupted work (rebuildable
// with permission) from an unrelated non-empty directory (refused).
const provisioningMarker = ".ava-provisioning"

func (m *Manager) writeMarker(root string) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("create installation directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(root, provisioningMarker), nil, 0o600); err != nil {
		return fmt.Errorf("write provisioning marker: %w", err)
	}
	return nil
}

func (m *Manager) removeMarker(root string) error {
	return os.Remove(filepath.Join(root, provisioningMarker))
}

func hasMarker(root string) bool {
	_, err := os.Stat(filepath.Join(root, provisioningMarker))
	return err == nil
}

// resolveEntrypoint maps the selected runtime path to an executable:
// an owned installation (via receipt), a user-created virtualenv or
// executable, or — when explicitly permitted — a missing/empty
// dedicated location to provision. It never repairs an unrelated
// environment: a non-empty directory without a receipt is refused.
func (m *Manager) resolveEntrypoint(ctx context.Context, rawPath string, allowInstall bool) (string, error) {
	root := canonical(rawPath)
	if root == "" {
		return "", StateError("runtime path is required")
	}

	info, err := os.Stat(root)
	switch {
	case err == nil && info.IsDir():
		r, rerr := m.readReceipt(root)
		if rerr != nil {
			// A completed install whose entrypoint later vanished keeps
			// its receipt: only that recorded location may be rebuilt,
			// and only with explicit permission.
			if !allowInstall {
				return "", rerr
			}
			rec, recErr := m.readReceiptRecord(root)
			if recErr != nil || rec == nil {
				return "", rerr
			}
			return m.installRuntime(ctx, root)
		}
		if r != nil {
			return r.Entrypoint, nil
		}
		if exe := findEntrypoint(root); exe != "" {
			return exe, nil
		}
		empty, eerr := dirIsEmpty(root)
		if eerr != nil {
			return "", fmt.Errorf("inspect runtime path: %w", eerr)
		}
		// Debris from an interrupted ava install carries the
		// provisioning marker: rebuilding that root with permission
		// beats wedging the path forever. Any other non-empty
		// directory is someone else's and is refused.
		if !empty && !hasMarker(root) {
			return "", StateError(fmt.Sprintf("%s is not an ava-managed Hindsight runtime and is not empty — point the path at an existing installation, or choose a new directory", clip(root, 200)))
		}
		if !allowInstall {
			return "", StateError(fmt.Sprintf("hindsight is not installed at %s — enable Install if missing, or point the path at an existing installation", clip(root, 200)))
		}
		return m.installRuntime(ctx, root)
	case err == nil:
		if !executableFile(root) {
			return "", StateError(fmt.Sprintf("%s is not an executable", clip(root, 200)))
		}
		return root, nil
	case errors.Is(err, os.ErrNotExist):
		if !allowInstall {
			return "", StateError(fmt.Sprintf("hindsight is not installed at %s — enable Install if missing, or point the path at an existing installation", root))
		}
		return m.installRuntime(ctx, root)
	default:
		return "", fmt.Errorf("inspect runtime path: %w", err)
	}
}

func executableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode()&0o111 != 0
}

// findEntrypoint recognises a Hindsight install directory: the venv
// layout ava provisions, or a user's venv with hindsight-api in bin/.
func findEntrypoint(dir string) string {
	name := "hindsight-api"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	for _, candidate := range []string{
		filepath.Join(dir, "bin", name),
		filepath.Join(dir, name),
	} {
		if executableFile(candidate) {
			return candidate
		}
	}
	return ""
}

func dirIsEmpty(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
}

func parseUint(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("parse %q", s)
	}
	return n, nil
}
