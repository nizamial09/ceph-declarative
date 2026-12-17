package discovery

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const (
	fsidA = "aaaaaaaa-1111-2222-3333-444444444444"
	fsidB = "bbbbbbbb-1111-2222-3333-444444444444"
	fsidC = "cccccccc-1111-2222-3333-444444444444"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

// makeStateRun creates <stateDir>/runs/<fsid>/state.json so the cluster looks like a cephdecl run.
func makeStateRun(t *testing.T, stateDir, fsid string) {
	t.Helper()
	writeFile(t, filepath.Join(stateDir, "runs", fsid, "state.json"), `{"fsid":"`+fsid+`"}`)
}

// makeVarCluster creates <varDir>/<fsid> with a daemon subdirectory (standard cephadm layout).
func makeVarCluster(t *testing.T, varDir, fsid string) {
	t.Helper()
	mkdir(t, filepath.Join(varDir, fsid, "mon."+fsid))
}

func TestDiscoverFromStateDirOnly(t *testing.T) {
	stateDir := t.TempDir()
	makeStateRun(t, stateDir, fsidA)

	clusters, err := Discover(Options{
		StateDir:      stateDir,
		VarLibCephDir: filepath.Join(t.TempDir(), "absent"),
		EtcCephDir:    filepath.Join(t.TempDir(), "absent"),
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(clusters) != 1 || clusters[0].FSID != fsidA || !clusters[0].HasRunState {
		t.Fatalf("expected one run-state cluster, got %+v", clusters)
	}
}

func TestDiscoverFromVarLibOnly(t *testing.T) {
	varDir := t.TempDir()
	makeVarCluster(t, varDir, fsidA)

	clusters, err := Discover(Options{
		StateDir:      filepath.Join(t.TempDir(), "absent"),
		VarLibCephDir: varDir,
		EtcCephDir:    filepath.Join(t.TempDir(), "absent"),
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(clusters) != 1 || clusters[0].FSID != fsidA || clusters[0].HasRunState {
		t.Fatalf("expected one var-lib cluster without run state, got %+v", clusters)
	}
}

func TestDiscoverFromCephConfSectionsAndComments(t *testing.T) {
	cases := []struct {
		name string
		conf string
		want string
	}{
		{
			name: "global section with inline comments and mixed case",
			conf: "# a comment\n; another\n[global]\n   fsid = AAAAAAAA-1111-2222-3333-444444444444   ; inline\n  mon_host = 1.2.3.4\n",
			want: fsidA,
		},
		{
			name: "top-level before any section",
			conf: "fsid = aaaaaaaa-1111-2222-3333-444444444444\n[global]\nmon_host = x\n",
			want: fsidA,
		},
		{
			name: "fsid only under a non-global section is ignored",
			conf: "[mon]\nfsid = aaaaaaaa-1111-2222-3333-444444444444\n",
			want: "",
		},
		{
			name: "fully commented fsid is ignored",
			conf: "[global]\n# fsid = aaaaaaaa-1111-2222-3333-444444444444\n",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			etcDir := t.TempDir()
			writeFile(t, filepath.Join(etcDir, "ceph.conf"), tc.conf)

			clusters, err := Discover(Options{
				StateDir:      filepath.Join(t.TempDir(), "absent"),
				VarLibCephDir: filepath.Join(t.TempDir(), "absent"),
				EtcCephDir:    etcDir,
			})
			if err != nil {
				t.Fatalf("Discover: %v", err)
			}
			if tc.want == "" {
				if len(clusters) != 0 {
					t.Fatalf("expected no clusters, got %+v", clusters)
				}
				return
			}
			if len(clusters) != 1 || clusters[0].FSID != tc.want {
				t.Fatalf("expected %q, got %+v", tc.want, clusters)
			}
		})
	}
}

func TestDiscoverDeduplicatesAcrossSources(t *testing.T) {
	stateDir := t.TempDir()
	varDir := t.TempDir()
	etcDir := t.TempDir()
	makeStateRun(t, stateDir, fsidA)
	makeVarCluster(t, varDir, fsidA)
	writeFile(t, filepath.Join(etcDir, "ceph.conf"), "[global]\nfsid = "+fsidA+"\n")

	clusters, err := Discover(Options{StateDir: stateDir, VarLibCephDir: varDir, EtcCephDir: etcDir})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(clusters) != 1 {
		t.Fatalf("expected a single deduplicated cluster, got %+v", clusters)
	}
	if !clusters[0].HasRunState {
		t.Fatalf("merged cluster should carry HasRunState from the state dir: %+v", clusters[0])
	}
	// /etc/ceph/ceph.conf matches the FSID, so it is the resolved config.
	if clusters[0].ConfigPath != filepath.Join(etcDir, "ceph.conf") {
		t.Fatalf("expected etc config path, got %q", clusters[0].ConfigPath)
	}
}

func TestDiscoverIgnoresNonUUIDAndEmptyVarDirs(t *testing.T) {
	varDir := t.TempDir()
	makeVarCluster(t, varDir, fsidA) // valid, has a daemon dir
	// Non-UUID directories cephadm keeps alongside clusters.
	for _, name := range []string{"crash", "tmp", "bootstrap-osd", "mon", "osd"} {
		mkdir(t, filepath.Join(varDir, name))
	}
	// An empty leftover UUID directory (no daemon dirs or config files) must be ignored.
	mkdir(t, filepath.Join(varDir, fsidB))
	// A UUID directory carrying only a config file counts.
	writeFile(t, filepath.Join(varDir, fsidC, "config"), "[global]\n")

	clusters, err := Discover(Options{
		StateDir:      filepath.Join(t.TempDir(), "absent"),
		VarLibCephDir: varDir,
		EtcCephDir:    filepath.Join(t.TempDir(), "absent"),
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	got := FSIDs(clusters)
	want := []string{fsidA, fsidC}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected %v (sorted, non-UUID/empty ignored), got %v", want, got)
	}
}

func TestDiscoverMultipleClustersSorted(t *testing.T) {
	varDir := t.TempDir()
	makeVarCluster(t, varDir, fsidC)
	makeVarCluster(t, varDir, fsidA)
	makeVarCluster(t, varDir, fsidB)

	clusters, err := Discover(Options{
		StateDir:      filepath.Join(t.TempDir(), "absent"),
		VarLibCephDir: varDir,
		EtcCephDir:    filepath.Join(t.TempDir(), "absent"),
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	got := FSIDs(clusters)
	want := []string{fsidA, fsidB, fsidC}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected sorted %v, got %v", want, got)
	}
}

func TestCephDataDirFSIDs(t *testing.T) {
	t.Run("missing dir is empty not error", func(t *testing.T) {
		got, err := CephDataDirFSIDs(filepath.Join(t.TempDir(), "absent"))
		if err != nil || len(got) != 0 {
			t.Fatalf("expected (nil,nil), got (%v,%v)", got, err)
		}
	})
	t.Run("uuid daemon dirs only", func(t *testing.T) {
		varDir := t.TempDir()
		makeVarCluster(t, varDir, fsidB)
		makeVarCluster(t, varDir, fsidA)
		mkdir(t, filepath.Join(varDir, "not-a-cluster"))
		got, err := CephDataDirFSIDs(varDir)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(got, []string{fsidA, fsidB}) {
			t.Fatalf("expected sorted [A B], got %v", got)
		}
	})
}

func TestResolveConnectionPrefersMatchingEtcConf(t *testing.T) {
	etcDir := t.TempDir()
	varDir := t.TempDir()
	writeFile(t, filepath.Join(etcDir, "ceph.conf"), "[global]\nfsid = "+fsidA+"\n")
	writeFile(t, filepath.Join(etcDir, "ceph.client.admin.keyring"), "key")

	config, keyring := ResolveConnection(fsidA, Options{EtcCephDir: etcDir, VarLibCephDir: varDir})
	if config != filepath.Join(etcDir, "ceph.conf") {
		t.Fatalf("expected etc ceph.conf, got %q", config)
	}
	if keyring != filepath.Join(etcDir, "ceph.client.admin.keyring") {
		t.Fatalf("expected etc admin keyring, got %q", keyring)
	}
}

func TestResolveConnectionFallsBackToVarLib(t *testing.T) {
	etcDir := t.TempDir()
	varDir := t.TempDir()
	// /etc/ceph/ceph.conf belongs to a DIFFERENT cluster, so it must not be used for fsidA.
	writeFile(t, filepath.Join(etcDir, "ceph.conf"), "[global]\nfsid = "+fsidB+"\n")
	writeFile(t, filepath.Join(varDir, fsidA, "config"), "[global]\nfsid = "+fsidA+"\n")
	writeFile(t, filepath.Join(varDir, fsidA, "keyring"), "key")

	config, keyring := ResolveConnection(fsidA, Options{EtcCephDir: etcDir, VarLibCephDir: varDir})
	if config != filepath.Join(varDir, fsidA, "config") {
		t.Fatalf("expected var-lib config fallback, got %q", config)
	}
	if keyring != filepath.Join(varDir, fsidA, "keyring") {
		t.Fatalf("expected var-lib keyring fallback, got %q", keyring)
	}
}

func TestResolveConnectionMatchesWhenEtcConfHasNoFSID(t *testing.T) {
	etcDir := t.TempDir()
	writeFile(t, filepath.Join(etcDir, "ceph.conf"), "[global]\nmon_host = 1.2.3.4\n")
	writeFile(t, filepath.Join(etcDir, "ceph.client.admin.keyring"), "key")

	// A conf with no declared fsid has no conflict, so it is used.
	config, _ := ResolveConnection(fsidA, Options{EtcCephDir: etcDir, VarLibCephDir: t.TempDir()})
	if config != filepath.Join(etcDir, "ceph.conf") {
		t.Fatalf("expected etc ceph.conf when it declares no conflicting fsid, got %q", config)
	}
}
