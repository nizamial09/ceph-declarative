package clients

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// HostCommandRunner executes commands on the local host with optional cephadm shell fallback.
type HostCommandRunner struct {
	CephadmBinary string
}

// NewHostCommandRunner returns a runner using "cephadm" from PATH by default.
func NewHostCommandRunner() *HostCommandRunner {
	return &HostCommandRunner{
		CephadmBinary: "cephadm",
	}
}

// RunHostCommand executes a host binary and returns only stdout.
// On failure, stderr is attached to the returned error for diagnostics.
func (runner *HostCommandRunner) RunHostCommand(ctx context.Context, binaryName string, args ...string) ([]byte, error) {
	resolvedBinary, err := resolveExecutable(binaryName)
	if err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, resolvedBinary, args...)

	var stdoutBuffer bytes.Buffer
	var stderrBuffer bytes.Buffer
	command.Stdout = &stdoutBuffer
	command.Stderr = &stderrBuffer

	if err := command.Run(); err != nil {
		stderrMessage := strings.TrimSpace(stderrBuffer.String())
		if stderrMessage != "" {
			return nil, fmt.Errorf("command %q failed: %w (stderr: %s)", formatCommandForLog(binaryName, args), err, stderrMessage)
		}
		return nil, fmt.Errorf("command %q failed: %w", formatCommandForLog(binaryName, args), err)
	}

	return stdoutBuffer.Bytes(), nil
}

// RunHostCommandStreaming executes a long-running command (such as cephadm bootstrap)
// and streams its stdout/stderr to the caller-provided writers so operators see live
// progress. stdout and stderr are kept on separate writers so the caller can tag or
// route them independently; nil writers discard that stream.
func (runner *HostCommandRunner) RunHostCommandStreaming(ctx context.Context, stdout io.Writer, stderr io.Writer, binaryName string, args ...string) error {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	resolvedBinary, err := resolveExecutable(binaryName)
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, resolvedBinary, args...)
	command.Stdout = stdout
	command.Stderr = stderr

	if err := command.Run(); err != nil {
		return fmt.Errorf("command %q failed: %w", formatCommandForLog(binaryName, args), err)
	}

	return nil
}

// RunCephTool runs a Ceph utility (such as radosgw-admin) directly if installed on the host,
// or falls back to `cephadm shell -- <toolName> <args...>` when running on clean/immutable hosts.
func (runner *HostCommandRunner) RunCephTool(ctx context.Context, toolName string, args ...string) ([]byte, error) {
	if binaryPath, err := exec.LookPath(toolName); err == nil {
		return runner.RunHostCommand(ctx, binaryPath, args...)
	}

	cephadmBinary := runner.CephadmBinary
	if cephadmBinary == "" {
		cephadmBinary = "cephadm"
	}

	shellArgs := make([]string, 0, len(args)+3)
	shellArgs = append(shellArgs, "shell", "--", toolName)
	shellArgs = append(shellArgs, args...)

	return runner.RunHostCommand(ctx, cephadmBinary, shellArgs...)
}

const redactionMarker = "[REDACTED]"

// sensitiveCommandFlags are CLI flags whose value is a secret and must never appear in a logged
// or persisted command string. Both "--flag value" and "--flag=value" forms are redacted.
var sensitiveCommandFlags = map[string]bool{
	"--initial-dashboard-password": true,
	"--dashboard-password":         true,
	"--registry-password":          true,
	"--ssh-private-key":            true,
	"--access-key":                 true,
	"--secret-key":                 true,
}

// formatCommandForLog renders a command for inclusion in an error/log string, replacing the value
// of any sensitive flag with [REDACTED] before the string is ever constructed, so secrets passed
// on the argv (e.g. cephadm's --initial-dashboard-password) cannot leak into errors, state.json,
// events.jsonl, or status output.
func formatCommandForLog(binaryName string, args []string) string {
	if len(args) == 0 {
		return binaryName
	}
	redacted := make([]string, len(args))
	redactNextValue := false
	for index, arg := range args {
		if redactNextValue {
			redacted[index] = redactionMarker
			redactNextValue = false
			continue
		}
		if equalsIndex := strings.IndexByte(arg, '='); equalsIndex >= 0 && sensitiveCommandFlags[arg[:equalsIndex]] {
			redacted[index] = arg[:equalsIndex+1] + redactionMarker
			continue
		}
		redacted[index] = arg
		if sensitiveCommandFlags[arg] {
			redactNextValue = true
		}
	}
	return binaryName + " " + strings.Join(redacted, " ")
}

// trustedCephadmDirs are the only directories cephadm is resolved from, so a writable/attacker
// PATH entry cannot redirect the root-run bootstrap to a malicious binary. Overridable in tests.
var trustedCephadmDirs = []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"}

// cephadmFileExists reports whether path is an existing regular file; a seam for offline tests.
var cephadmFileExists = func(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// resolveExecutable resolves the binary to run. A name containing a path separator is trusted as
// given (callers that pre-resolved an absolute path, and shells like /bin/sh in tests). The bare
// name "cephadm" is resolved from trustedCephadmDirs only — never the ambient PATH. Any other bare
// name is passed through unchanged (e.g. tools already resolved via exec.LookPath in RunCephTool).
func resolveExecutable(binaryName string) (string, error) {
	if strings.ContainsRune(binaryName, filepath.Separator) {
		return binaryName, nil
	}
	if binaryName == "cephadm" {
		return ResolveCephadmBinary(binaryName)
	}
	return binaryName, nil
}

// ResolveCephadmBinary returns the absolute path to cephadm from a trusted system directory, or a
// clear error listing the searched locations when it is not found. An explicit path (containing a
// separator) is trusted and only checked for existence.
func ResolveCephadmBinary(configured string) (string, error) {
	if strings.ContainsRune(configured, filepath.Separator) {
		if cephadmFileExists(configured) {
			return configured, nil
		}
		return "", fmt.Errorf("cephadm binary %q not found", configured)
	}
	name := configured
	if name == "" {
		name = "cephadm"
	}
	for _, dir := range trustedCephadmDirs {
		candidate := filepath.Join(dir, name)
		if cephadmFileExists(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("cephadm not found in any trusted path (%s)", strings.Join(trustedCephadmDirs, ", "))
}
