package bootstrap

import (
	"os"
	"path/filepath"
	"testing"
)

// makeClusterDir creates <dataDir>/<fsid>/mon.<fsid> so the directory looks like a bootstrapped
// cluster to the discovery scan.
func makeClusterDir(t *testing.T, dataDir, fsid string) {
	t.Helper()
	monDir := filepath.Join(dataDir, fsid, "mon."+fsid)
	if err := os.MkdirAll(monDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
}

func TestDiscoverLocalClusterFSIDsIn(t *testing.T) {
	t.Run("zero clusters", func(t *testing.T) {
		got, err := DiscoverLocalClusterFSIDsIn(t.TempDir())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected no clusters, got %v", got)
		}
	})

	t.Run("missing data dir is empty not error", func(t *testing.T) {
		got, err := DiscoverLocalClusterFSIDsIn(filepath.Join(t.TempDir(), "absent"))
		if err != nil || len(got) != 0 {
			t.Fatalf("missing data dir should yield (nil,nil), got (%v,%v)", got, err)
		}
	})

	t.Run("single cluster", func(t *testing.T) {
		dir := t.TempDir()
		makeClusterDir(t, dir, "aaaaaaaa-1111-2222-3333-444444444444")
		// A non-cluster directory (no mon.*) must be ignored.
		if err := os.MkdirAll(filepath.Join(dir, "not-a-cluster"), 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := DiscoverLocalClusterFSIDsIn(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 1 || got[0] != "aaaaaaaa-1111-2222-3333-444444444444" {
			t.Fatalf("expected one cluster, got %v", got)
		}
	})

	t.Run("multiple clusters sorted", func(t *testing.T) {
		dir := t.TempDir()
		makeClusterDir(t, dir, "bbbbbbbb-1111-2222-3333-444444444444")
		makeClusterDir(t, dir, "aaaaaaaa-1111-2222-3333-444444444444")
		got, err := DiscoverLocalClusterFSIDsIn(dir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 2 || got[0] >= got[1] {
			t.Fatalf("expected two lexically sorted clusters, got %v", got)
		}
	})
}
