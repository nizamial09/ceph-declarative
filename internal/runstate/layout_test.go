package runstate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureRootTightensExistingPermissions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "cephdecl-state")
	// Simulate a pre-existing, overly-permissive state root.
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	if err := EnsureRoot(root); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}

	info, err := os.Stat(root)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != dirPerm {
		t.Fatalf("expected state root tightened to %#o, got %#o", dirPerm, perm)
	}
}
