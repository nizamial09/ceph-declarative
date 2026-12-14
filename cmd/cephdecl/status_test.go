package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/runstate"
)

func sampleSnapshot() *runstate.Snapshot {
	started := time.Date(2026, 12, 10, 10, 42, 33, 0, time.UTC)
	return &runstate.Snapshot{
		Layout: runstate.NewLayout("/tmp", "fsid-123"),
		State: &runstate.State{
			RunID:     "20261210-104233-9f2a",
			FSID:      "fsid-123",
			PID:       48213,
			Status:    runstate.StatusRunning,
			CreatedAt: started,
			UpdatedAt: started.Add(90 * time.Second),
			// Stages set per-test.
		},
		WorkerAlive: true,
		Events: []runstate.Event{
			{TS: started, Level: "info", Stage: "bootstrap", Message: "checking cluster bootstrap state"},
			{TS: started.Add(15 * time.Second), Level: "info", Source: "cephadm", Message: "Pulling container image"},
		},
	}
}

func TestRenderTextShowsStagesAndLiveness(t *testing.T) {
	snapshot := sampleSnapshot()
	startedAt := snapshot.State.CreatedAt
	snapshot.State.Stages = []runstate.Stage{
		{Name: "manifest", Status: runstate.StageDone, StartedAt: &startedAt, ElapsedMS: 11, Summary: "hosts=3 services=2"},
		{Name: "bootstrap", Status: runstate.StageRunning, StartedAt: &startedAt, ElapsedMS: 37400, Summary: "Verifying IP 192.168.122.217 ..."},
		{Name: "connect", Status: runstate.StagePending},
		{Name: "apply", Status: runstate.StageSkipped},
		{Name: "readiness", Status: runstate.StagePending},
	}

	out := renderText(snapshot, nil, renderOptions{width: 100})

	for _, want := range []string{"fsid-123", "RUNNING", "alive", "manifest", "bootstrap", "running", "skipped", "Recent events"} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered text missing %q:\n%s", want, out)
		}
	}
	// Pending/skipped stages show a dash, not a bogus 0.0s.
	if !strings.Contains(out, "—") {
		t.Fatalf("expected an em-dash for pending/skipped elapsed:\n%s", out)
	}
}

// A skipped stage renders its summary so the SUMMARY column is never blank.
func TestRenderTextSkippedStageShowsSummary(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{
		{Name: "manifest", Status: runstate.StageDone, Summary: "parsed manifest"},
		{Name: "apply", Status: runstate.StageSkipped, Summary: "no hosts or services declared"},
		{Name: "readiness", Status: runstate.StageDone, Summary: "OSDs and services are ready"},
	}

	out := renderText(snapshot, nil, renderOptions{width: 100})

	if !strings.Contains(out, "no hosts or services declared") {
		t.Fatalf("skipped stage summary missing from output:\n%s", out)
	}
	// The skipped row must carry its summary on the same line as "skipped".
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "apply") && strings.Contains(line, "skipped") {
			if !strings.Contains(line, "no hosts or services declared") {
				t.Fatalf("skipped apply row has a blank summary:\n%q", line)
			}
		}
	}
}

// A legacy state.json that still contains the old "storage" stage renders cleanly (status
// iterates whatever stages exist and never assumes the new "resources" name).
func TestRenderTextLegacyStorageStage(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{
		{Name: "manifest", Status: runstate.StageDone, Summary: "parsed manifest"},
		{Name: "bootstrap", Status: runstate.StageDone, Summary: "bootstrapped cluster"},
		{Name: "connect", Status: runstate.StageDone, Summary: "verified live cluster FSID"},
		{Name: "apply", Status: runstate.StageDone, Summary: "hosts added"},
		{Name: "readiness", Status: runstate.StageDone, Summary: "ready"},
		{Name: "storage", Status: runstate.StageSkipped, Summary: "no resources"},
	}

	out := renderText(snapshot, nil, renderOptions{width: 100})

	if !strings.Contains(out, "storage") {
		t.Fatalf("legacy storage stage should still render:\n%s", out)
	}
}

func TestRenderTextCrashedWorker(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{{Name: "bootstrap", Status: runstate.StageRunning}}
	snapshot.WorkerAlive = false
	snapshot.Crashed = true
	snapshot.CrashTail = "librados: connection aborted\nSIGABRT"

	out := renderText(snapshot, nil, renderOptions{width: 100})
	if !strings.Contains(out, "\nError\n") {
		t.Fatalf("expected a dedicated Error block:\n%s", out)
	}
	if !strings.Contains(out, "worker exited unexpectedly") {
		t.Fatalf("expected crash explanation:\n%s", out)
	}
	if !strings.Contains(out, "SIGABRT") {
		t.Fatalf("expected worker.stderr tail in output:\n%s", out)
	}
	if !strings.Contains(out, "FAILED") || !strings.Contains(out, "dead") {
		t.Fatalf("expected FAILED/dead liveness:\n%s", out)
	}
}

func TestRenderTextWithLiveEnrichment(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{{Name: "bootstrap", Status: runstate.StageDone}}
	live := &LiveSummary{
		Available: true, OSDsUp: 1, OSDsIn: 1, OSDsTotal: 1, BlockingPGs: 0,
		Services: []liveServiceEntry{{Name: "rgw.foo", Running: 0, Size: 1}},
	}
	out := renderText(snapshot, live, renderOptions{width: 100})
	for _, want := range []string{"Cluster Health", "Storage", "1/1 OSDs up+in", "Services   0/1 ready", "pending/degraded: rgw.foo (0/1)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in cluster health output:\n%s", want, out)
		}
	}
}

func TestStatusDocumentJSON(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{{Name: "manifest", Status: runstate.StageDone, Summary: "ok"}}
	live := &LiveSummary{Available: true, OSDsUp: 1, OSDsIn: 1}

	data, err := json.Marshal(statusDocument(snapshot, live))
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("not valid json: %v", err)
	}
	if _, ok := decoded["state"]; !ok {
		t.Fatal("expected state key")
	}
	if decoded["worker_alive"] != true {
		t.Fatalf("expected worker_alive true, got %v", decoded["worker_alive"])
	}
	if _, ok := decoded["live"]; !ok {
		t.Fatal("expected live key when enrichment present")
	}
}
