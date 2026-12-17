// Package runstate manages file-backed state for background cephdecl runs: a per-FSID
// run directory holding a flock, an atomically-written state.json snapshot, an
// append-only events.jsonl feed, and raw cephadm/worker logs. It is deliberately
// CGO-free (no go-ceph) so it stays fast and trivially unit-testable; live cluster
// enrichment lives in the command layer.
package runstate

import (
	"fmt"
	"os"
	"path/filepath"
)

// DefaultRoot is the state root on a normal host. It typically requires root and is
// writable on RHEL Image Mode / ostree systems.
const DefaultRoot = "/var/lib/cephdecl"

const (
	dirPerm  = 0o700
	filePerm = 0o600
)

// Layout resolves all paths for a single cluster's run directory.
type Layout struct {
	Root string
	FSID string
}

// NewLayout returns a Layout for the given root and FSID. An empty root falls back
// to DefaultRoot.
func NewLayout(root, fsid string) *Layout {
	if root == "" {
		root = DefaultRoot
	}
	return &Layout{Root: root, FSID: fsid}
}

func (l *Layout) runsDir() string          { return filepath.Join(l.Root, "runs") }
func (l *Layout) RunDir() string           { return filepath.Join(l.runsDir(), l.FSID) }
func (l *Layout) StatePath() string        { return filepath.Join(l.RunDir(), "state.json") }
func (l *Layout) LockPath() string         { return filepath.Join(l.RunDir(), "apply.lock") }
func (l *Layout) EventsPath() string       { return filepath.Join(l.RunDir(), "events.jsonl") }
func (l *Layout) BootstrapLogPath() string { return filepath.Join(l.RunDir(), "bootstrap.log") }
func (l *Layout) WorkerStderrPath() string { return filepath.Join(l.RunDir(), "worker.stderr") }
func (l *Layout) LatestPath() string       { return filepath.Join(l.Root, "latest") }

// EnsureRoot creates the state root and runs/ directory. It hard-fails with an
// actionable hint when the root is not writable rather than silently falling back to
// another location (which would split run state across directories).
func EnsureRoot(root string) error {
	if root == "" {
		root = DefaultRoot
	}
	if err := os.MkdirAll(filepath.Join(root, "runs"), dirPerm); err != nil {
		if os.IsPermission(err) {
			return fmt.Errorf("state dir %q is not writable: run with sudo or pass --state-dir <dir>", root)
		}
		return fmt.Errorf("failed to create state dir %q: %w", root, err)
	}
	// MkdirAll does not tighten perms on a pre-existing root; enforce 0700 so an
	// overly-permissive state root (holding secrets-adjacent run state) is restricted.
	if err := os.Chmod(root, dirPerm); err != nil {
		return fmt.Errorf("failed to set state dir permissions on %q: %w", root, err)
	}
	return nil
}

// EnsureRunDir creates this cluster's run directory with restrictive permissions.
func (l *Layout) EnsureRunDir() error {
	if err := os.MkdirAll(l.RunDir(), dirPerm); err != nil {
		return fmt.Errorf("failed to create run dir %q: %w", l.RunDir(), err)
	}
	// MkdirAll may not tighten perms on pre-existing dirs; enforce explicitly.
	if err := os.Chmod(l.RunDir(), dirPerm); err != nil {
		return fmt.Errorf("failed to set run dir permissions: %w", err)
	}
	return nil
}

// WriteLatest atomically records the most recently applied FSID so status works
// without flags.
func WriteLatest(root, fsid string) error {
	if root == "" {
		root = DefaultRoot
	}
	return writeFileAtomic(filepath.Join(root, "latest"), []byte(fsid+"\n"), filePerm)
}

// ReadLatest returns the FSID recorded in the latest pointer.
func ReadLatest(root string) (string, error) {
	if root == "" {
		root = DefaultRoot
	}
	data, err := os.ReadFile(filepath.Join(root, "latest"))
	if err != nil {
		return "", err
	}
	fsid := string(data)
	for len(fsid) > 0 && (fsid[len(fsid)-1] == '\n' || fsid[len(fsid)-1] == ' ') {
		fsid = fsid[:len(fsid)-1]
	}
	if fsid == "" {
		return "", fmt.Errorf("latest pointer is empty")
	}
	return fsid, nil
}
