package runstate

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestLockContention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "apply.lock")

	first, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("first acquire failed: %v", err)
	}

	if _, err := AcquireLock(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("expected ErrLocked on contended acquire, got %v", err)
	}

	locked, err := IsLocked(path)
	if err != nil {
		t.Fatalf("IsLocked failed: %v", err)
	}
	if !locked {
		t.Fatal("expected IsLocked=true while held")
	}

	if err := first.Release(); err != nil {
		t.Fatalf("release failed: %v", err)
	}

	locked, err = IsLocked(path)
	if err != nil {
		t.Fatalf("IsLocked after release failed: %v", err)
	}
	if locked {
		t.Fatal("expected IsLocked=false after release")
	}

	// Lock is re-acquirable after release.
	again, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("re-acquire after release failed: %v", err)
	}
	_ = again.Release()
}

func TestIsLockedMissingFile(t *testing.T) {
	locked, err := IsLocked(filepath.Join(t.TempDir(), "does-not-exist.lock"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if locked {
		t.Fatal("missing lock file should report not locked")
	}
}

func TestCrashedWorkerDetection(t *testing.T) {
	root := t.TempDir()
	layout := NewLayout(root, "fsid-crash")
	if err := EnsureRoot(root); err != nil {
		t.Fatal(err)
	}
	if err := layout.EnsureRunDir(); err != nil {
		t.Fatal(err)
	}

	// Simulate a worker that wrote "running" state but died without releasing the lock
	// (the lock is simply never held here).
	state := NewState("run-x", "fsid-crash", 999999, "/m.yaml", "", "", []string{"manifest", "bootstrap"}, nil)
	if err := state.Write(layout.StatePath()); err != nil {
		t.Fatal(err)
	}

	snapshot, err := LoadSnapshot(layout, 10)
	if err != nil {
		t.Fatalf("LoadSnapshot failed: %v", err)
	}
	if !snapshot.Crashed {
		t.Fatal("expected crashed detection when state=running but lock unheld")
	}
	if snapshot.EffectiveStatus() != StatusFailed {
		t.Fatalf("expected effective status failed, got %s", snapshot.EffectiveStatus())
	}

	// With the lock actually held, it must NOT be reported as crashed.
	lock, err := AcquireLock(layout.LockPath())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	snapshot, err = LoadSnapshot(layout, 10)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Crashed {
		t.Fatal("must not report crashed while the lock is held")
	}
	if !snapshot.WorkerAlive {
		t.Fatal("expected WorkerAlive=true while lock held")
	}
}
