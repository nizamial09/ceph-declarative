package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/discovery"
	"github.com/nizamial09/ceph-declarative/internal/runstate"
)

const (
	extFSID1 = "11111111-1111-2222-3333-444444444444"
	extFSID2 = "22222222-1111-2222-3333-444444444444"
)

// withStatusSeams overrides the discovery and reachability seams for the duration of fn and
// restores them afterwards, keeping status tests offline (no librados, no real filesystem scan).
func withStatusSeams(t *testing.T, discover func(string) ([]discovery.DiscoveredCluster, error), reachable func(fsid, config, keyring string) error, fn func()) {
	t.Helper()
	origDiscover := discoverClustersForStatus
	origReachable := verifyExternalClusterReachable
	if discover != nil {
		discoverClustersForStatus = discover
	}
	if reachable != nil {
		verifyExternalClusterReachable = reachable
	}
	defer func() {
		discoverClustersForStatus = origDiscover
		verifyExternalClusterReachable = origReachable
	}()
	fn()
}

func TestResolveDefaultTargetSingleDiscovered(t *testing.T) {
	stateDir := t.TempDir()
	withStatusSeams(t, func(string) ([]discovery.DiscoveredCluster, error) {
		return []discovery.DiscoveredCluster{{FSID: extFSID1}}, nil
	}, nil, func() {
		layout, err := resolveDefaultTarget(stateDir)
		if err != nil {
			t.Fatalf("resolveDefaultTarget: %v", err)
		}
		if layout.FSID != extFSID1 {
			t.Fatalf("expected %s, got %s", extFSID1, layout.FSID)
		}
	})
}

func TestResolveDefaultTargetMultipleDiscoveredDisambiguates(t *testing.T) {
	stateDir := t.TempDir()
	withStatusSeams(t, func(string) ([]discovery.DiscoveredCluster, error) {
		return []discovery.DiscoveredCluster{{FSID: extFSID1}, {FSID: extFSID2}}, nil
	}, nil, func() {
		_, err := resolveDefaultTarget(stateDir)
		if err == nil {
			t.Fatal("expected disambiguation error")
		}
		if !strings.Contains(err.Error(), extFSID1) || !strings.Contains(err.Error(), extFSID2) {
			t.Fatalf("error should list both FSIDs, got %q", err)
		}
		if !strings.Contains(err.Error(), "--fsid") {
			t.Fatalf("error should suggest --fsid, got %q", err)
		}
	})
}

func TestResolveDefaultTargetFallsBackToLatest(t *testing.T) {
	stateDir := t.TempDir()
	if err := runstate.WriteLatest(stateDir, extFSID1); err != nil {
		t.Fatalf("WriteLatest: %v", err)
	}
	withStatusSeams(t, func(string) ([]discovery.DiscoveredCluster, error) {
		return nil, nil
	}, nil, func() {
		layout, err := resolveDefaultTarget(stateDir)
		if err != nil {
			t.Fatalf("resolveDefaultTarget: %v", err)
		}
		if layout.FSID != extFSID1 {
			t.Fatalf("expected latest %s, got %s", extFSID1, layout.FSID)
		}
	})
}

func TestSynthesizeExternalSnapshotReachable(t *testing.T) {
	stateDir := t.TempDir()
	layout := runstate.NewLayout(stateDir, extFSID1)
	cluster := discovery.DiscoveredCluster{FSID: extFSID1, ConfigPath: "/etc/ceph/ceph.conf", KeyringPath: "/etc/ceph/ceph.client.admin.keyring"}

	withStatusSeams(t, nil, func(fsid, config, keyring string) error {
		if fsid != extFSID1 || config != cluster.ConfigPath || keyring != cluster.KeyringPath {
			t.Fatalf("reachability probe got unexpected args: %s %s %s", fsid, config, keyring)
		}
		return nil
	}, func() {
		snapshot := synthesizeExternalSnapshot(layout, cluster)
		if snapshot.State.Status != runstate.StatusSucceeded {
			t.Fatalf("expected succeeded, got %s", snapshot.State.Status)
		}
		bootstrapStage := snapshot.State.Stage("bootstrap")
		if bootstrapStage == nil || bootstrapStage.Status != runstate.StageSkipped {
			t.Fatalf("bootstrap stage should be skipped, got %+v", bootstrapStage)
		}
		if !strings.Contains(bootstrapStage.Summary, "externally bootstrapped") {
			t.Fatalf("unexpected bootstrap summary: %q", bootstrapStage.Summary)
		}
		for _, name := range []string{"connect", "apply", "readiness"} {
			stage := snapshot.State.Stage(name)
			if stage == nil || stage.Status != runstate.StageSkipped || stage.Summary == "" {
				t.Fatalf("stage %s should be skipped with a summary, got %+v", name, stage)
			}
		}
	})

	// Synthesis must write nothing to disk.
	if _, err := os.Stat(layout.StatePath()); !os.IsNotExist(err) {
		t.Fatalf("synthesis must not write state.json, stat err = %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(stateDir, "runs")); len(entries) != 0 {
		t.Fatalf("synthesis must not create any run directories, found %d", len(entries))
	}
}

func TestSynthesizeExternalSnapshotUnreachable(t *testing.T) {
	layout := runstate.NewLayout(t.TempDir(), extFSID1)
	cluster := discovery.DiscoveredCluster{FSID: extFSID1, ConfigPath: "/etc/ceph/ceph.conf"}

	withStatusSeams(t, nil, func(string, string, string) error {
		return errors.New("connection refused")
	}, func() {
		snapshot := synthesizeExternalSnapshot(layout, cluster)
		if snapshot.State.Status != runstate.StatusFailed {
			t.Fatalf("expected failed, got %s", snapshot.State.Status)
		}
		if !strings.Contains(snapshot.State.Error, "connection refused") {
			t.Fatalf("expected reachability error surfaced, got %q", snapshot.State.Error)
		}
	})
}

func TestLoadStatusSnapshotPrefersExistingState(t *testing.T) {
	stateDir := t.TempDir()
	layout := runstate.NewLayout(stateDir, extFSID1)
	if err := layout.EnsureRunDir(); err != nil {
		t.Fatalf("EnsureRunDir: %v", err)
	}
	state := runstate.NewState("run-1", extFSID1, 0, "", "", "", baseStages, nil)
	state.Status = runstate.StatusSucceeded
	if err := state.Write(layout.StatePath()); err != nil {
		t.Fatalf("write state: %v", err)
	}

	// Even though discovery would synthesize, a real state.json must take precedence.
	discoverCalled := false
	withStatusSeams(t, func(string) ([]discovery.DiscoveredCluster, error) {
		discoverCalled = true
		return []discovery.DiscoveredCluster{{FSID: extFSID1}}, nil
	}, nil, func() {
		snapshot, err := loadStatusSnapshot(layout, stateDir, 0)
		if err != nil {
			t.Fatalf("loadStatusSnapshot: %v", err)
		}
		if snapshot.State.RunID != "run-1" {
			t.Fatalf("expected persisted run, got %+v", snapshot.State)
		}
	})
	if discoverCalled {
		t.Fatal("discovery must not run when state.json exists")
	}
}

func TestLoadStatusSnapshotSynthesizesExternal(t *testing.T) {
	stateDir := t.TempDir()
	layout := runstate.NewLayout(stateDir, extFSID1)

	withStatusSeams(t, func(string) ([]discovery.DiscoveredCluster, error) {
		return []discovery.DiscoveredCluster{{FSID: extFSID1, ConfigPath: "/etc/ceph/ceph.conf"}}, nil
	}, func(string, string, string) error {
		return nil
	}, func() {
		snapshot, err := loadStatusSnapshot(layout, stateDir, 0)
		if err != nil {
			t.Fatalf("loadStatusSnapshot: %v", err)
		}
		if snapshot.State.FSID != extFSID1 || snapshot.State.Status != runstate.StatusSucceeded {
			t.Fatalf("unexpected synthesized snapshot: %+v", snapshot.State)
		}
		// The synthesized document carries the identical stage/status schema.
		if len(snapshot.State.Stages) != len(baseStages) {
			t.Fatalf("expected %d stages, got %d", len(baseStages), len(snapshot.State.Stages))
		}
	})
}

func TestLoadStatusSnapshotUnknownFSIDReturnsNotExist(t *testing.T) {
	stateDir := t.TempDir()
	layout := runstate.NewLayout(stateDir, extFSID2)

	withStatusSeams(t, func(string) ([]discovery.DiscoveredCluster, error) {
		return []discovery.DiscoveredCluster{{FSID: extFSID1}}, nil
	}, nil, func() {
		_, err := loadStatusSnapshot(layout, stateDir, 0)
		if !os.IsNotExist(err) {
			t.Fatalf("expected not-exist error for unknown FSID, got %v", err)
		}
	})
}

func TestStatusDocumentSchemaStableForExternal(t *testing.T) {
	layout := runstate.NewLayout(t.TempDir(), extFSID1)
	cluster := discovery.DiscoveredCluster{FSID: extFSID1}

	withStatusSeams(t, nil, func(string, string, string) error { return nil }, func() {
		snapshot := synthesizeExternalSnapshot(layout, cluster)
		document := statusDocument(snapshot, nil)
		for _, key := range []string{"state", "worker_alive", "crashed", "events"} {
			if _, ok := document[key]; !ok {
				t.Fatalf("status JSON missing key %q", key)
			}
		}
		// No live read was supplied, so the live key must be absent (schema unchanged).
		if _, ok := document["live"]; ok {
			t.Fatal("did not expect a live key without a live summary")
		}
	})
}
