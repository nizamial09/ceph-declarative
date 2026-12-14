package clients

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestHostCommandRunnerSeparatesStdoutAndStderr(t *testing.T) {
	runner := NewHostCommandRunner()

	// Simulate a cephadm shell banner printed to stderr alongside JSON on stdout
	output, err := runner.RunHostCommand(
		context.Background(),
		"/bin/sh",
		"-c",
		`echo "Inferring fsid 588a44b8-db80-4573-820f-b2f4c4d0268a" >&2; echo '{"status":"ok"}'`,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var decoded map[string]string
	if err := json.Unmarshal(output, &decoded); err != nil {
		t.Fatalf("stdout was corrupted by stderr; json.Unmarshal failed: %v (raw: %q)", err, string(output))
	}
	if decoded["status"] != "ok" {
		t.Fatalf("expected status=ok, got %q", decoded["status"])
	}
}

func TestHostCommandRunnerIncludesStderrOnFailure(t *testing.T) {
	runner := NewHostCommandRunner()

	_, err := runner.RunHostCommand(
		context.Background(),
		"/bin/sh",
		"-c",
		`echo "radosgw-admin: authentication failed" >&2; exit 1`,
	)
	if err == nil {
		t.Fatal("expected error for non-zero exit code, got nil")
	}
	if !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("expected error message to include stderr text, got: %v", err)
	}
}
