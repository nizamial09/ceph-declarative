package clients

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestFormatCommandForLogRedactsSensitiveFlags(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"space separated", []string{"bootstrap", "--initial-dashboard-password", "supersecretpass", "--registry-password", "regsecret"}},
		{"equals form", []string{"bootstrap", "--initial-dashboard-password=supersecretpass", "--registry-password=regsecret"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rendered := formatCommandForLog("cephadm", tc.args)
			if strings.Contains(rendered, "supersecretpass") || strings.Contains(rendered, "regsecret") {
				t.Fatalf("secret leaked into command log: %q", rendered)
			}
			if !strings.Contains(rendered, redactionMarker) {
				t.Fatalf("expected %s in redacted command, got %q", redactionMarker, rendered)
			}
			// Non-secret tokens must survive.
			if !strings.Contains(rendered, "bootstrap") {
				t.Fatalf("non-secret arg was dropped: %q", rendered)
			}
		})
	}
}

func TestRunHostCommandStreamingRedactsSecretsInError(t *testing.T) {
	runner := NewHostCommandRunner()
	// /bin/sh has a path separator so it is executed as-is; it exits non-zero to force the error.
	err := runner.RunHostCommandStreaming(
		context.Background(), nil, nil,
		"/bin/sh", "-c", "exit 7", "--initial-dashboard-password", "supersecretpass",
	)
	if err == nil {
		t.Fatal("expected a non-zero exit error")
	}
	if strings.Contains(err.Error(), "supersecretpass") {
		t.Fatalf("secret leaked into streaming error: %v", err)
	}
	if !strings.Contains(err.Error(), redactionMarker) {
		t.Fatalf("expected redaction marker in error, got %v", err)
	}
}

func TestResolveCephadmBinaryFindsTrustedPath(t *testing.T) {
	trustedDir := t.TempDir()
	cephadmPath := filepath.Join(trustedDir, "cephadm")

	restoreDirs := trustedCephadmDirs
	restoreExists := cephadmFileExists
	trustedCephadmDirs = []string{"/nonexistent/sbin", trustedDir}
	cephadmFileExists = func(path string) bool { return path == cephadmPath }
	defer func() {
		trustedCephadmDirs = restoreDirs
		cephadmFileExists = restoreExists
	}()

	resolved, err := ResolveCephadmBinary("cephadm")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved != cephadmPath {
		t.Fatalf("expected %q, got %q", cephadmPath, resolved)
	}
}

func TestResolveCephadmBinaryNotFoundReportsSearchedPaths(t *testing.T) {
	restoreDirs := trustedCephadmDirs
	restoreExists := cephadmFileExists
	trustedCephadmDirs = []string{"/usr/sbin", "/usr/bin"}
	cephadmFileExists = func(string) bool { return false }
	defer func() {
		trustedCephadmDirs = restoreDirs
		cephadmFileExists = restoreExists
	}()

	_, err := ResolveCephadmBinary("cephadm")
	if err == nil {
		t.Fatal("expected not-found error")
	}
	for _, dir := range []string{"/usr/sbin", "/usr/bin"} {
		if !strings.Contains(err.Error(), dir) {
			t.Fatalf("error should list searched path %q, got %v", dir, err)
		}
	}
}

func TestResolveCephadmBinaryExplicitPath(t *testing.T) {
	restoreExists := cephadmFileExists
	cephadmFileExists = func(path string) bool { return path == "/opt/ceph/cephadm" }
	defer func() { cephadmFileExists = restoreExists }()

	resolved, err := ResolveCephadmBinary("/opt/ceph/cephadm")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved != "/opt/ceph/cephadm" {
		t.Fatalf("expected the explicit path, got %q", resolved)
	}

	if _, err := ResolveCephadmBinary("/opt/ceph/missing"); err == nil {
		t.Fatal("expected error for a missing explicit path")
	}
}
