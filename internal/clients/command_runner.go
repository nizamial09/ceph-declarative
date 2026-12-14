package clients

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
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
	command := exec.CommandContext(ctx, binaryName, args...)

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

	command := exec.CommandContext(ctx, binaryName, args...)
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

func formatCommandForLog(binaryName string, args []string) string {
	if len(args) == 0 {
		return binaryName
	}
	return binaryName + " " + strings.Join(args, " ")
}
