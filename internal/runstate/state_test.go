package runstate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStateWriteIsAtomicAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	state := NewState("run-1", "fsid-abc", 1234, "/abs/manifest.yaml", "/etc/ceph/ceph.conf", "/etc/ceph/keyring",
		[]string{"manifest", "bootstrap", "apply"}, map[string]string{"apply": "no hosts or services declared"})
	if err := state.Write(path); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	// No leftover temp files in the directory (atomic rename cleaned up).
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if entry.Name() != "state.json" {
			t.Fatalf("unexpected leftover file after atomic write: %s", entry.Name())
		}
	}

	loaded, err := LoadState(path)
	if err != nil {
		t.Fatalf("load failed: %v", err)
	}
	if loaded.RunID != "run-1" || loaded.FSID != "fsid-abc" || loaded.PID != 1234 {
		t.Fatalf("round-trip mismatch: %+v", loaded)
	}
	if loaded.KeyringPath != "/etc/ceph/keyring" {
		t.Fatalf("expected keyring path preserved, got %q", loaded.KeyringPath)
	}
	applyStage := loaded.Stage("apply")
	if applyStage == nil || applyStage.Status != StageSkipped {
		t.Fatalf("expected apply stage pre-marked skipped, got %+v", applyStage)
	}
	if bootstrap := loaded.Stage("bootstrap"); bootstrap == nil || bootstrap.Status != StagePending {
		t.Fatalf("expected bootstrap pending, got %+v", bootstrap)
	}
}

func TestStateFilePermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	state := NewState("r", "f", 1, "m", "", "", []string{"manifest"}, nil)
	if err := state.Write(path); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != filePerm {
		t.Fatalf("expected %o permissions, got %o", filePerm, perm)
	}
}
