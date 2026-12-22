package memory

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

// The pinned, code-owned installation recipe. Only these Hindsight
// releases are offered by update checks; the package index's "latest"
// is never installed blindly.
const (
	PinnedHindsightVersion = "1.3.0"
	PinnedUVVersion        = "0.13.10"
	PinnedPythonVersion    = "3.13"
)

var supportedVersions = []string{PinnedHindsightVersion}

func latestSupportedVersion() string {
	return supportedVersions[len(supportedVersions)-1]
}

// The lockfiles are the exact wheel set each supported release
// installs: every package pinned with its hashes and resolved for all
// platforms by
//
//	uv pip compile --universal --generate-hashes --python-version 3.13
//
// from lock/requirements-<version>.in. The openai and embedded-pg0
// bounds live in those inputs; regenerate a lockfile whenever its .in
// changes.

func lockfile(version string) ([]byte, error) {
	return lockFS.ReadFile("lock/requirements-" + version + ".txt")
}

// commandRunner runs one external command. Tests replace it; the
// default captures bounded combined output for diagnosis.
type commandRunner func(ctx context.Context, dir, name string, args, env []string) error

// pipeWaitDelay bounds how long Wait keeps waiting on a child that
// ignores cancellation or on an I/O pipe a leftover grandchild still
// holds. Tests shorten it.
var pipeWaitDelay = 5 * time.Second

var runCommand commandRunner = func(ctx context.Context, dir, name string, args, env []string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	out := &tailWriter{max: 16 << 10}
	cmd.Stdout = out
	cmd.Stderr = out
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return terminateGroup(cmd) }
	cmd.WaitDelay = pipeWaitDelay
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			// The direct child may have left its own children in the
			// group holding the pipes; the kill reaches them without
			// another wait.
			_ = killGroup(cmd)
		}
		msg := clip(strings.TrimSpace(out.String()), 1200)
		if msg == "" {
			return fmt.Errorf("%s: %w", filepath.Base(name), err)
		}
		return fmt.Errorf("%s: %w: %s", filepath.Base(name), err, msg)
	}
	return nil
}

// installer provisions one installation root. Each release gets its
// own immutable virtualenv; the receipt is the commit point.
type installer struct {
	root string
	http *http.Client
	run  commandRunner
	log  zerolog.Logger
}

// installRuntime provisions the root and records ownership. The
// provisioning marker goes down before any file is written and comes
// off only after the receipt lands, so an interrupted install stays
// recognizable as ava's own incomplete work and can be rebuilt with
// permission instead of wedging the path. The whole package operation
// is deadline-bounded: a stalled mirror must not hold the transition
// lock (and thereby shutdown) forever.
func (m *Manager) installRuntime(ctx context.Context, root string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, InstallBudget)
	defer cancel()

	if err := m.writeMarker(root); err != nil {
		return "", err
	}
	inst := &installer{
		root: root,
		http: &http.Client{Timeout: 15 * time.Minute},
		run:  m.run,
		log:  m.log,
	}
	r, err := inst.install(ctx, initialInstallVersion())
	if err != nil {
		return "", err
	}
	if err := m.writeReceipt(r); err != nil {
		return "", err
	}
	_ = m.removeMarker(root)
	return r.Entrypoint, nil
}

func (i *installer) install(ctx context.Context, version string) (receipt, error) {
	root := canonical(i.root)
	if root == "" {
		return receipt{}, errors.New("installation path is required")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return receipt{}, fmt.Errorf("create installation directory: %w", err)
	}
	entrypoint := filepath.Join(root, "versions", version, "venv", "bin", "hindsight-api")
	if executableFile(entrypoint) {
		return receipt{Path: root, Entrypoint: entrypoint, Version: version, Python: PinnedPythonVersion, Recipe: receiptRecipeVersion}, nil
	}

	uv, err := i.ensureUV(ctx)
	if err != nil {
		return receipt{}, err
	}
	venv := filepath.Join(root, "versions", version, "venv")
	env := i.env()
	i.log.Info().Str("root", root).Str("version", version).Msg("memory: installing Hindsight runtime")
	if err := i.run(ctx, root, uv, []string{"venv", "--python", PinnedPythonVersion, venv}, env); err != nil {
		return receipt{}, fmt.Errorf("create runtime environment: %w", err)
	}
	python := filepath.Join(venv, "bin", "python")
	lock, err := lockfile(version)
	if err != nil {
		return receipt{}, fmt.Errorf("no pinned requirements for Hindsight %s: %w", version, err)
	}
	lockPath := filepath.Join(root, "versions", version, "requirements.txt")
	if err := os.WriteFile(lockPath, lock, 0o600); err != nil {
		return receipt{}, fmt.Errorf("write runtime requirements: %w", err)
	}
	if err := i.run(ctx, root, uv,
		[]string{"pip", "install", "--python", python, "--require-hashes", "--no-deps", "-r", lockPath},
		env); err != nil {
		return receipt{}, fmt.Errorf("install Hindsight %s: %w", version, err)
	}
	if !executableFile(entrypoint) {
		return receipt{}, fmt.Errorf("hindsight %s did not install its hindsight-api entrypoint", version)
	}
	return receipt{Path: root, Entrypoint: entrypoint, Version: version, Python: PinnedPythonVersion, Recipe: receiptRecipeVersion}, nil
}

// env keeps every install artifact — managed Python, wheels cache,
// config — inside the installation root. The user's shell profile,
// system Python, and global cache are never touched.
func (i *installer) env() []string {
	env := append(baseEnv(),
		"HOME="+filepath.Join(i.root, "toolchain", "home"),
		"UV_PYTHON_INSTALL_DIR="+filepath.Join(i.root, "toolchain", "python"),
		"UV_CACHE_DIR="+filepath.Join(i.root, "cache", "uv"),
		"UV_NO_PROGRESS=1",
		"NO_COLOR=1",
		"PYTHONNOUSERSITE=1",
	)
	return env
}

// ensureUV fetches the pinned uv release directly and verifies the
// digest pinned in this file. No remote shell installer runs and no
// system package manager is modified.
func (i *installer) ensureUV(ctx context.Context) (string, error) {
	dir := filepath.Join(i.root, "toolchain")
	exe := filepath.Join(dir, "uv")
	if executableFile(exe) {
		return exe, nil
	}
	artifact, ok := uvArtifact()
	if !ok {
		return "", StateError(fmt.Sprintf("automatic runtime installation is not supported on %s/%s — point the runtime path at an installed hindsight-api", runtime.GOOS, runtime.GOARCH))
	}
	want, ok := uvDigests[artifact]
	if !ok {
		return "", fmt.Errorf("no pinned checksum for %s", artifact)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create toolchain directory: %w", err)
	}
	url := fmt.Sprintf("https://github.com/astral-sh/uv/releases/download/%s/%s", PinnedUVVersion, artifact)
	archive := filepath.Join(dir, ".uv-download.tar.gz")
	defer func() { _ = os.Remove(archive) }()
	if err := i.download(ctx, url, archive); err != nil {
		return "", err
	}
	got, err := fileSHA256(archive)
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(got, want) {
		return "", errors.New("uv download checksum mismatch")
	}
	if err := extractUV(archive, exe); err != nil {
		return "", err
	}
	return exe, nil
}

// uvDigests pins the SHA-256 of every uv artifact this build can
// download. The digest lives in code: a .sha256 fetched from the same
// origin at install time only detects transport corruption, not a
// tampered release, and this binary is executed as the user.
var uvDigests = map[string]string{
	"uv-x86_64-unknown-linux-gnu.tar.gz":  "bf65ac1a0af10f92c522d91ac096c7c0a39657647b155577e7836c2cbbb4526c",
	"uv-aarch64-unknown-linux-gnu.tar.gz": "14590f644805a6234ffe071154340669e38137f38e60aa9629690119704107d2",
}

func (i *installer) download(ctx context.Context, url, dest string) error {
	resp, err := i.response(ctx, url)
	if err != nil {
		return fmt.Errorf("download uv: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download uv: HTTP %d", resp.StatusCode)
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create uv download: %w", err)
	}
	if _, err := io.Copy(f, io.LimitReader(resp.Body, 256<<20)); err != nil {
		_ = f.Close()
		return fmt.Errorf("download uv: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close uv download: %w", err)
	}
	return nil
}

func (i *installer) response(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	return i.http.Do(req)
}

func uvArtifact() (string, bool) {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64":
		return "uv-x86_64-unknown-linux-gnu.tar.gz", true
	case "linux/arm64":
		return "uv-aarch64-unknown-linux-gnu.tar.gz", true
	default:
		return "", false
	}
}

func extractUV(archive, dest string) error {
	f, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("open uv archive: %w", err)
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("read uv archive: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("uv archive has no uv executable")
		}
		if err != nil {
			return fmt.Errorf("read uv archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != "uv" {
			continue
		}
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return fmt.Errorf("create uv executable: %w", err)
		}
		if _, err := io.Copy(out, io.LimitReader(tr, 128<<20)); err != nil {
			_ = out.Close()
			return fmt.Errorf("extract uv: %w", err)
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("close uv executable: %w", err)
		}
		return nil
	}
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("hash uv download: %w", err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hash uv download: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
