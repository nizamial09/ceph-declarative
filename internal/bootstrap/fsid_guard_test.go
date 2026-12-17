package bootstrap

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

const (
	guardFSIDA = "aaaaaaaa-1111-2222-3333-444444444444"
	guardFSIDB = "bbbbbbbb-1111-2222-3333-444444444444"
	guardFSIDC = "cccccccc-1111-2222-3333-444444444444"
)

// makeLocalCluster writes a UUID-named cephadm data dir with a daemon subdir so discovery treats it
// as a present cluster.
func makeLocalCluster(t *testing.T, dataDir, fsid string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dataDir, fsid, "mon."+fsid), 0o755); err != nil {
		t.Fatalf("mkdir cluster %s: %v", fsid, err)
	}
}

func TestEnsureBootstrappedMultiClusterTargetMatchIsIdempotent(t *testing.T) {
	dataDir := t.TempDir()
	makeLocalCluster(t, dataDir, guardFSIDA)
	makeLocalCluster(t, dataDir, guardFSIDB)

	bootstrapper := NewBootstrapper(&fakeCommandRunner{}, nil)
	bootstrapper.CephDataDir = dataDir

	// Target B, which is present alongside A — must be reported as already bootstrapped, not a
	// conflict just because A is also on the host.
	result, err := bootstrapper.EnsureClusterBootstrapped(
		context.Background(),
		&manifest.ParsedManifest{TargetFSID: guardFSIDB},
	)
	if err != nil {
		t.Fatalf("unexpected conflict error for a present target on a multi-cluster host: %v", err)
	}
	if !result.AlreadyBootstrapped || result.FSID != guardFSIDB {
		t.Fatalf("expected AlreadyBootstrapped for %s, got %+v", guardFSIDB, result)
	}
}

func TestEnsureBootstrappedMultiClusterTargetAbsentConflicts(t *testing.T) {
	dataDir := t.TempDir()
	makeLocalCluster(t, dataDir, guardFSIDA)
	makeLocalCluster(t, dataDir, guardFSIDB)

	bootstrapper := NewBootstrapper(&fakeCommandRunner{}, nil)
	bootstrapper.CephDataDir = dataDir

	// Target C, which is NOT present: this is a genuine conflict (host runs other clusters).
	_, err := bootstrapper.EnsureClusterBootstrapped(
		context.Background(),
		&manifest.ParsedManifest{TargetFSID: guardFSIDC},
	)
	if err == nil {
		t.Fatal("expected a conflict error when the target FSID is absent on a multi-cluster host")
	}
	// The error should name the existing clusters so the operator can see what is present.
	if !strings.Contains(err.Error(), guardFSIDA) || !strings.Contains(err.Error(), guardFSIDB) {
		t.Fatalf("conflict error should list existing FSIDs, got %v", err)
	}
}
