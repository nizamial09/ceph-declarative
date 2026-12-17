//go:build e2e

// Package e2e holds the end-to-end suite for cephdecl. It is gated behind the `e2e` build tag so it
// never runs during a normal `go test ./...`, and it is stdlib-only (no new go.mod dependencies):
// it drives a real, throwaway, SSH-accessible Linux VM through the actual `cephdecl` binary,
// exercising cephadm bootstrap, CGO librados, RGW provisioning, external-cluster discovery, and the
// examples/terraform wrapper.
//
// SAFETY: the suite is destructive (it bootstraps and tears down a Ceph cluster). It refuses to run
// unless E2E_ALLOW_DESTRUCTIVE=1 and E2E_HOST are set, so it can never touch a non-throwaway host.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// config is the resolved suite configuration, read once from the environment.
type config struct {
	host         string
	sshUser      string
	sshKey       string
	sshPort      string
	binary       string // local path to the compiled cephdecl binary to upload (fallback)
	rpm          string // local path to the cephdecl RPM to install (preferred; pulls in librados2)
	monIP        string
	image        string // optional ClusterSpec container image override
	secondHost   string // optional second node
	runTerraform bool
	keepCluster  bool
}

// Per-command SSH timeout for short commands; long operations pass their own context.
const (
	shortSSHTimeout = 2 * time.Minute
	longOpTimeout   = 15 * time.Minute
	sentinelSecret  = "e2e-sentinel-secret-999"
	stateRoot       = "/var/lib/cephdecl"
)

// loadConfig reads and validates the environment. It SKIPS (never silently passes) when the
// required safety guards are absent, with an actionable message.
func loadConfig(t *testing.T) config {
	t.Helper()

	host := strings.TrimSpace(os.Getenv("E2E_HOST"))
	if host == "" {
		t.Skip("E2E_HOST is empty: set E2E_HOST=<throwaway-vm> and E2E_ALLOW_DESTRUCTIVE=1 to run the e2e suite (see test/e2e/README.md)")
	}
	if os.Getenv("E2E_ALLOW_DESTRUCTIVE") != "1" {
		t.Skip("E2E_ALLOW_DESTRUCTIVE is not 1: this suite is destructive and will bootstrap/tear down a Ceph cluster; set E2E_ALLOW_DESTRUCTIVE=1 to confirm the target is a throwaway host")
	}

	cfg := config{
		host:         host,
		sshUser:      envOrDefault("E2E_SSH_USER", "root"),
		sshKey:       expandHome(envOrDefault("E2E_SSH_KEY", "~/.ssh/id_rsa")),
		sshPort:      envOrDefault("E2E_SSH_PORT", "22"),
		binary:       envOrDefault("E2E_BINARY", "../../bin/cephdecl"),
		rpm:          strings.TrimSpace(os.Getenv("E2E_RPM")),
		monIP:        envOrDefault("E2E_MON_IP", host),
		image:        strings.TrimSpace(os.Getenv("E2E_IMAGE")),
		secondHost:   strings.TrimSpace(os.Getenv("E2E_SECOND_HOST")),
		runTerraform: os.Getenv("E2E_RUN_TERRAFORM") == "1",
		keepCluster:  os.Getenv("E2E_KEEP_CLUSTER") == "1",
	}

	// Prefer installing the RPM: `dnf install` resolves the librados2 runtime dependency, which a
	// bare binary upload cannot. Use E2E_RPM when set, otherwise auto-discover the newest RPM built
	// by `make rpm` under dist/rpmbuild/RPMS/.
	if cfg.rpm == "" {
		cfg.rpm = discoverBuiltRPM()
	}
	if cfg.rpm != "" {
		if abs, err := filepath.Abs(cfg.rpm); err == nil {
			cfg.rpm = abs
		}
		if _, err := os.Stat(cfg.rpm); err != nil {
			t.Fatalf("E2E_RPM %q not found: build it first with `make rpm` (err: %v)", cfg.rpm, err)
		}
		return cfg
	}

	// No RPM: fall back to uploading the bare binary (requires librados2 already on the VM).
	if abs, err := filepath.Abs(cfg.binary); err == nil {
		cfg.binary = abs
	}
	if _, err := os.Stat(cfg.binary); err != nil {
		t.Fatalf("no RPM found and E2E_BINARY %q is missing: run `make rpm` (preferred) or `make build` first (err: %v)", cfg.binary, err)
	}
	return cfg
}

// discoverBuiltRPM returns the newest *.rpm under dist/rpmbuild/RPMS/, or "" if none exist. It
// skips source RPMs (SRPMS are built elsewhere; RPMS holds only installable binary packages).
func discoverBuiltRPM() string {
	root, err := filepath.Abs("../../dist/rpmbuild/RPMS")
	if err != nil {
		return ""
	}
	var newest string
	var newestModTime int64
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".rpm") {
			return nil
		}
		// Skip the debug sidecar packages; only the main package carries the cephdecl binary.
		if strings.Contains(entry.Name(), "-debuginfo") || strings.Contains(entry.Name(), "-debugsource") {
			return nil
		}
		info, statErr := entry.Info()
		if statErr != nil {
			return nil
		}
		if modTime := info.ModTime().UnixNano(); modTime > newestModTime {
			newestModTime = modTime
			newest = path
		}
		return nil
	})
	return newest
}

func envOrDefault(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

// expandHome expands a leading ~ to the current user's home directory.
func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
	}
	return path
}

func (c config) target() string { return c.sshUser + "@" + c.host }

// sudo returns "sudo " for a non-root SSH user, so cephdecl (which must run as root) is invoked
// correctly regardless of the login user.
func (c config) sudo() string {
	if c.sshUser == "root" {
		return ""
	}
	return "sudo "
}

// baseSSHOptions are shared by ssh and scp: batch mode (never prompt), auto-accept the host key for
// a throwaway VM, and a bounded connect timeout.
func (c config) baseSSHOptions() []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ConnectTimeout=15",
		"-i", c.sshKey,
	}
}

// commandResult captures the outcome of a remote command.
type commandResult struct {
	stdout   string
	stderr   string
	exitCode int
	err      error
}

// ssh runs a command on the target over SSH and returns its captured output. It does NOT fail the
// test on a non-zero exit; callers inspect commandResult.
func (c config) ssh(ctx context.Context, command string) commandResult {
	args := c.baseSSHOptions()
	args = append(args, "-p", c.sshPort, c.target(), command)
	return runLocal(ctx, "ssh", args...)
}

// mustSSH runs a command and fails the test if it does not exit 0, returning trimmed stdout.
func (c config) mustSSH(ctx context.Context, t *testing.T, command string) string {
	t.Helper()
	result := c.ssh(ctx, command)
	if result.err != nil || result.exitCode != 0 {
		t.Fatalf("remote command failed (exit %d): %s\nstdout: %s\nstderr: %s\nerr: %v",
			result.exitCode, command, result.stdout, result.stderr, result.err)
	}
	return strings.TrimSpace(result.stdout)
}

// scpUp copies a local file to a remote path.
func (c config) scpUp(ctx context.Context, t *testing.T, localPath, remotePath string) {
	t.Helper()
	args := c.baseSSHOptions()
	// scp uses uppercase -P for the port.
	args = append(args, "-P", c.sshPort, localPath, c.target()+":"+remotePath)
	result := runLocal(ctx, "scp", args...)
	if result.err != nil || result.exitCode != 0 {
		t.Fatalf("scp %s -> %s failed (exit %d): %s / %s / %v",
			localPath, remotePath, result.exitCode, result.stdout, result.stderr, result.err)
	}
}

// runLocal executes a local command with a context deadline, capturing stdout/stderr and exit code.
func runLocal(ctx context.Context, name string, args ...string) commandResult {
	command := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()

	result := commandResult{stdout: stdout.String(), stderr: stderr.String(), err: err}
	if err == nil {
		result.exitCode = 0
		return result
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		result.exitCode = exitErr.ExitCode()
		// A non-zero exit is reported via exitCode, not err, so callers can assert on it.
		result.err = nil
	} else {
		result.exitCode = -1
	}
	return result
}

// withTimeout returns a context bounded by the given duration, registering cancellation cleanup.
func withTimeout(t *testing.T, parent context.Context, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, d)
	t.Cleanup(cancel)
	return ctx
}

// newUUID returns a random RFC-4122 v4 UUID using only the standard library.
func newUUID(t *testing.T) string {
	t.Helper()
	var buffer [16]byte
	if _, err := rand.Read(buffer[:]); err != nil {
		t.Fatalf("failed to generate UUID: %v", err)
	}
	buffer[6] = (buffer[6] & 0x0f) | 0x40 // version 4
	buffer[8] = (buffer[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", buffer[0:4], buffer[4:6], buffer[6:8], buffer[8:10], buffer[10:16])
}

// --- remote helpers ---------------------------------------------------------

// installCephdecl puts a working cephdecl on the target and verifies it runs. It prefers the RPM
// (whose dnf install pulls in the librados2 runtime dependency); if no RPM is configured it falls
// back to uploading the bare binary, which requires librados2 to already be present on the VM.
func (c config) installCephdecl(ctx context.Context, t *testing.T) {
	t.Helper()
	if c.rpm != "" {
		c.installFromRPM(ctx, t)
	} else {
		c.uploadBinary(ctx, t)
	}
	version := c.mustSSH(ctx, t, "cephdecl version")
	t.Logf("installed cephdecl: %s", firstLine(version))
}

// installFromRPM copies the RPM to the target and installs it with dnf/yum, which resolves the
// librados2 runtime dependency from the VM's configured repositories.
func (c config) installFromRPM(ctx context.Context, t *testing.T) {
	t.Helper()
	remoteDir := c.mustSSH(ctx, t, "mktemp -d")
	remoteRPM := remoteDir + "/cephdecl.rpm"
	c.scpUp(ctx, t, c.rpm, remoteRPM)
	// Reinstall semantics so re-running the suite over an existing install still succeeds.
	c.mustSSH(ctx, t, fmt.Sprintf(
		"%ssh -c 'if command -v dnf >/dev/null 2>&1; then dnf install -y %q; else yum install -y %q; fi' && rm -rf %q",
		c.sudo(), remoteRPM, remoteRPM, remoteDir))
}

// uploadBinary installs the compiled binary directly (fallback when no RPM is available).
func (c config) uploadBinary(ctx context.Context, t *testing.T) {
	t.Helper()
	remoteTemp := c.mustSSH(ctx, t, "mktemp")
	c.scpUp(ctx, t, c.binary, remoteTemp)
	c.mustSSH(ctx, t, fmt.Sprintf("%sinstall -m 0755 %q /usr/local/bin/cephdecl && rm -f %q",
		c.sudo(), remoteTemp, remoteTemp))
}

// pushManifestDir writes the given files into a fresh remote directory and returns its path.
func (c config) pushManifestDir(ctx context.Context, t *testing.T, files map[string]string) string {
	t.Helper()
	localDir := t.TempDir()
	remoteDir := c.mustSSH(ctx, t, "mktemp -d")
	for name, content := range files {
		localPath := filepath.Join(localDir, name)
		if err := os.WriteFile(localPath, []byte(content), 0o600); err != nil {
			t.Fatalf("write local manifest %q: %v", name, err)
		}
		c.scpUp(ctx, t, localPath, remoteDir+"/"+name)
	}
	return remoteDir
}

// cephadmShell runs a command inside `cephadm shell --` on the live cluster and returns stdout,
// failing the test on error. Used for independent verification against the real cluster.
func (c config) cephadmShell(ctx context.Context, t *testing.T, cephCommand string) string {
	t.Helper()
	return c.mustSSH(ctx, t, fmt.Sprintf("%scephadm shell -- %s", c.sudo(), cephCommand))
}

// stateRootExists reports whether /var/lib/cephdecl exists on the target.
func (c config) stateRootExists(ctx context.Context, t *testing.T) bool {
	t.Helper()
	result := c.ssh(ctx, fmt.Sprintf("test -e %s", stateRoot))
	return result.exitCode == 0
}

// assertStateRootAbsent fails the test if /var/lib/cephdecl exists (zero-side-effect checks).
func (c config) assertStateRootAbsent(ctx context.Context, t *testing.T, context string) {
	t.Helper()
	if c.stateRootExists(ctx, t) {
		t.Fatalf("%s: %s must NOT exist (zero-side-effect violation)", context, stateRoot)
	}
}

// assertNoRunState fails the test if any run state (runs/<fsid>/ or a `latest` pointer) exists.
// Unlike assertStateRootAbsent, it tolerates an empty /var/lib/cephdecl, which the RPM's tmpfiles.d
// entry pre-creates (0700) at install time. It is the correct zero-side-effect check for `plan`,
// which must never write run state even though the state root may already exist.
func (c config) assertNoRunState(ctx context.Context, t *testing.T, context string) {
	t.Helper()
	// -A lists everything except . and ..; empty output means no run dirs (or runs/ is absent).
	runs := c.ssh(ctx, fmt.Sprintf("%ssh -c 'ls -A %s/runs 2>/dev/null || true'", c.sudo(), stateRoot))
	latest := c.ssh(ctx, fmt.Sprintf("%ssh -c 'ls -A %s/latest 2>/dev/null || true'", c.sudo(), stateRoot))
	if strings.TrimSpace(runs.stdout) != "" || strings.TrimSpace(latest.stdout) != "" {
		t.Fatalf("%s: %s must hold no run state (zero-side-effect violation)\nruns: %s\nlatest: %s",
			context, stateRoot, runs.stdout, latest.stdout)
	}
}

// dumpDiagnostics captures state for debugging a failed run. It never fails the test itself.
func (c config) dumpDiagnostics(ctx context.Context, t *testing.T) {
	t.Helper()
	t.Log("=== e2e diagnostics ===")
	if status := c.ssh(ctx, c.sudo()+"cephdecl status --json"); strings.TrimSpace(status.stdout) != "" {
		t.Logf("cephdecl status --json:\n%s", status.stdout)
	}
	if listing := c.ssh(ctx, fmt.Sprintf("%sls -laR %s 2>/dev/null", c.sudo(), stateRoot)); strings.TrimSpace(listing.stdout) != "" {
		t.Logf("%s listing:\n%s", stateRoot, listing.stdout)
	}
	// Redacted tail of every events.jsonl (the recorder already scrubs secrets, but strip anything
	// that resembles the sentinel defensively before logging).
	events := c.ssh(ctx, fmt.Sprintf("%sfind %s -name events.jsonl -exec tail -n 20 {} + 2>/dev/null", c.sudo(), stateRoot))
	if trimmed := strings.TrimSpace(events.stdout); trimmed != "" {
		t.Logf("events.jsonl tail (redacted):\n%s", strings.ReplaceAll(trimmed, sentinelSecret, "***REDACTED***"))
	}
}

func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx]
	}
	return s
}
