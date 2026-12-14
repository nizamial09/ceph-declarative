package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nizamial09/ceph-declarative/internal/runstate"
)

// maxLineWidth returns the widest line (in runes) in text.
func maxLineWidth(text string) int {
	widest := 0
	for _, line := range strings.Split(text, "\n") {
		if w := utf8.RuneCountInString(line); w > widest {
			widest = w
		}
	}
	return widest
}

func TestWordWrapRespectsWidthAndPreservesContent(t *testing.T) {
	message := "orch apply returned an error: Module cephadm is not currently enabled; run ceph mgr module enable cephadm and retry the apply"
	const width = 30

	lines := wordWrap(message, width)
	if len(lines) < 2 {
		t.Fatalf("expected the message to wrap onto multiple lines, got %d", len(lines))
	}
	for _, line := range lines {
		if utf8.RuneCountInString(line) > width {
			t.Fatalf("line exceeds width %d: %q", width, line)
		}
	}
	// No content is lost: rejoining on spaces reproduces the original words.
	if got := strings.Join(strings.Fields(strings.Join(lines, " ")), " "); got != message {
		t.Fatalf("wrap lost content:\n want %q\n  got %q", message, got)
	}
}

func TestWordWrapHardSplitsLongToken(t *testing.T) {
	token := strings.Repeat("x", 25)
	lines := wordWrap(token, 10)
	if len(lines) != 3 {
		t.Fatalf("expected a 25-char token to hard-split into 3 lines at width 10, got %d: %v", len(lines), lines)
	}
	if strings.Join(lines, "") != token {
		t.Fatalf("hard-split lost content: %v", lines)
	}
}

func TestRenderClusterHealthAggregatesAndCaps(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{{Name: "readiness", Status: runstate.StageRunning}}

	live := &LiveSummary{Available: true, OSDsUp: 12, OSDsIn: 12, OSDsTotal: 12}
	// 12 healthy RGW services + 8 healthy MDS services = 20 ready of 30 (non-OSD).
	for i := 0; i < 12; i++ {
		live.Services = append(live.Services, liveServiceEntry{Name: fmt.Sprintf("rgw.%d", i), Running: 1, Size: 1})
	}
	for _, suffix := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		live.Services = append(live.Services, liveServiceEntry{Name: "mds." + suffix, Running: 1, Size: 1})
	}
	// 10 degraded NFS services -> should be capped at 8 with "(+2 more)".
	for i := 0; i < 10; i++ {
		live.Services = append(live.Services, liveServiceEntry{Name: fmt.Sprintf("nfs.%d", i), Running: 0, Size: 1})
	}

	out := renderText(snapshot, live, renderOptions{width: 120})

	if !strings.Contains(out, "Services   20/30 ready · 20 daemons (mds: 8, rgw: 12)") {
		t.Fatalf("expected aggregated ready summary:\n%s", out)
	}
	if !strings.Contains(out, "pending/degraded: nfs.0 (0/1)") || !strings.Contains(out, "nfs.7 (0/1)") {
		t.Fatalf("expected first 8 degraded services listed:\n%s", out)
	}
	if !strings.Contains(out, "(+2 more; use --services to view all)") {
		t.Fatalf("expected overflow hint for capped degraded list:\n%s", out)
	}
	if strings.Contains(out, "nfs.8") || strings.Contains(out, "nfs.9") {
		t.Fatalf("degraded services beyond the cap must not be listed inline:\n%s", out)
	}
	if !strings.Contains(out, "Storage    12/12 OSDs up+in · 0 blocking PGs") {
		t.Fatalf("expected storage sub-line:\n%s", out)
	}
}

// TestRenderClusterHealthExcludesOSDServices verifies OSD services are not double-counted
// in the Services line: OSDs are reported only by the Storage line (verified via osdmap),
// matching how the readiness gate filters osd specs out of the service-count check.
func TestRenderClusterHealthExcludesOSDServices(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{{Name: "readiness", Status: runstate.StageDone}}

	// Mirrors the reported real-world cluster: crash, mgr, mon, an osd drive group, rgw.
	live := &LiveSummary{
		Available: true, OSDsUp: 2, OSDsIn: 2, OSDsTotal: 2,
		Services: []liveServiceEntry{
			{Name: "crash", Running: 2, Size: 2},
			{Name: "mgr", Running: 2, Size: 2},
			{Name: "mon", Running: 2, Size: 5},
			{Name: "osd.default_drive_group", Running: 2, Size: 0},
			{Name: "rgw.foo", Running: 1, Size: 1},
		},
	}

	out := renderText(snapshot, live, renderOptions{width: 100})

	// OSDs counted once, in Storage.
	if !strings.Contains(out, "Storage    2/2 OSDs up+in · 0 blocking PGs") {
		t.Fatalf("expected storage line:\n%s", out)
	}
	// Services excludes the osd drive group: 4 services, 3 ready, mon degraded. The
	// breakdown sums running daemons per type (crash 2 + mgr 2 + rgw.foo 1 = 5), not rows.
	if !strings.Contains(out, "Services   3/4 ready · 5 daemons (crash: 2, mgr: 2, rgw: 1)") {
		t.Fatalf("expected osd-free daemon-total aggregation:\n%s", out)
	}
	if !strings.Contains(out, "pending/degraded: mon (2/5)") {
		t.Fatalf("expected mon listed as degraded:\n%s", out)
	}
	// The osd service must not surface in the Services section at all (no "osd:" tally,
	// no misleading "osd.default_drive_group (2/0)" degraded entry).
	if strings.Contains(out, "osd:") || strings.Contains(out, "osd.default_drive_group (") {
		t.Fatalf("osd services must not appear in the Services section:\n%s", out)
	}
}

// With the schedulable host count known, non-colocated service targets are capped to it, so
// a mon with size 5 on a 2-host cluster reads 2/2 (ready) instead of a false 2/5 degraded.
func TestRenderClusterHealthCapsServiceTargetByHosts(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{{Name: "readiness", Status: runstate.StageDone}}

	converged := &LiveSummary{
		Available: true, OSDsUp: 2, OSDsIn: 2, OSDsTotal: 2,
		HostsOnline: 2, HostsTotal: 2, SchedulableHosts: 2,
		Services: []liveServiceEntry{
			{Name: "mon", Running: 2, Size: 5},   // capped to 2 -> ready
			{Name: "crash", Running: 2, Size: 2}, // ready
		},
	}
	out := renderText(snapshot, converged, renderOptions{width: 100})
	if !strings.Contains(out, "Hosts      2/2 online") {
		t.Fatalf("expected hosts line:\n%s", out)
	}
	if !strings.Contains(out, "Services   2/2 ready") {
		t.Fatalf("mon should be ready at 2/2 once capped to hosts:\n%s", out)
	}
	if strings.Contains(out, "pending/degraded") {
		t.Fatalf("no service should be degraded:\n%s", out)
	}

	// While still deploying, mon shows against the capped target, not the nominal size.
	converging := &LiveSummary{
		Available: true, OSDsUp: 2, OSDsIn: 2, OSDsTotal: 2,
		HostsOnline: 2, HostsTotal: 2, SchedulableHosts: 2,
		Services: []liveServiceEntry{
			{Name: "mon", Running: 1, Size: 5}, // capped to 2 -> degraded 1/2
		},
	}
	out = renderText(snapshot, converging, renderOptions{width: 100})
	if !strings.Contains(out, "mon (1/2)") {
		t.Fatalf("expected mon degraded against capped target 1/2:\n%s", out)
	}
}

// A cluster with no OSDs renders a clean Storage line instead of "0/0 OSDs up+in".
func TestRenderClusterHealthNoOSDs(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{{Name: "readiness", Status: runstate.StageDone}}

	live := &LiveSummary{
		Available: true, OSDsUp: 0, OSDsIn: 0, OSDsTotal: 0,
		HostsOnline: 2, HostsTotal: 2, SchedulableHosts: 2,
		Services: []liveServiceEntry{{Name: "mon", Running: 2, Size: 5}},
	}
	out := renderText(snapshot, live, renderOptions{width: 100})
	if !strings.Contains(out, "no OSDs deployed") {
		t.Fatalf("expected a clean no-OSD storage line:\n%s", out)
	}
	if strings.Contains(out, "OSDs up+in") {
		t.Fatalf("should not show up+in wording when no OSDs exist:\n%s", out)
	}
}

// The Run/Cluster header lines use space-padded, aligned label columns and never tabs.
func TestRenderHeaderAlignmentNoTabs(t *testing.T) {
	// Running state exercises the pid-bearing Run line.
	running := sampleSnapshot()
	running.State.Status = runstate.StatusRunning
	// Completed state exercises the shorter Run line.
	done := sampleSnapshot()
	done.State.Status = runstate.StatusSucceeded
	done.WorkerAlive = false

	for _, snapshot := range []*runstate.Snapshot{running, done} {
		var builder strings.Builder
		renderHeader(&builder, snapshot)
		out := builder.String()

		if strings.Contains(out, "\t") {
			t.Fatalf("header must not contain tabs:\n%q", out)
		}
		if !strings.HasPrefix(out, "Cluster   ") { // "Cluster" + 3 spaces = 10-wide column
			t.Fatalf("Cluster label column misaligned:\n%q", out)
		}
		if !strings.Contains(out, "\nRun       ") { // "Run" + 7 spaces = 10-wide column
			t.Fatalf("Run label column misaligned with Cluster:\n%q", out)
		}
	}
}

// The Services breakdown sums running daemons per type across multiple rows of the same type.
func TestRenderClusterHealthDaemonTotals(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{{Name: "readiness", Status: runstate.StageDone}}

	live := &LiveSummary{
		Available: true, OSDsUp: 1, OSDsIn: 1, OSDsTotal: 1,
		Services: []liveServiceEntry{
			{Name: "rgw.a", Running: 3, Size: 3},
			{Name: "rgw.b", Running: 2, Size: 2},
		},
	}
	out := renderText(snapshot, live, renderOptions{width: 100})
	if !strings.Contains(out, "Services   2/2 ready · 5 daemons (rgw: 5)") {
		t.Fatalf("expected running-daemon totals per type:\n%s", out)
	}
}

func TestRenderServicesTable(t *testing.T) {
	live := &LiveSummary{
		Available: true,
		Services: []liveServiceEntry{
			{Name: "rgw.east", Running: 1, Size: 2}, // degraded
			{Name: "mon", Running: 3, Size: 3},      // ready
			{Name: "osd.all", Running: 0, Size: 0},  // pending
		},
	}

	out := renderServicesTable(live)

	for _, want := range []string{"SERVICE", "TYPE", "RUNNING", "STATUS", "ready", "degraded", "pending", "1/2"} {
		if !strings.Contains(out, want) {
			t.Fatalf("services table missing %q:\n%s", want, out)
		}
	}
	// Rows are sorted alphabetically by service name: mon, osd.all, rgw.east.
	monIdx := strings.Index(out, "mon")
	osdIdx := strings.Index(out, "osd.all")
	rgwIdx := strings.Index(out, "rgw.east")
	if !(monIdx < osdIdx && osdIdx < rgwIdx) {
		t.Fatalf("expected alphabetical service ordering:\n%s", out)
	}
}

func TestRenderServicesTableEmpty(t *testing.T) {
	if got := renderServicesTable(nil); !strings.Contains(got, "No live cluster data") {
		t.Fatalf("expected no-data message, got %q", got)
	}
	if got := renderServicesTable(&LiveSummary{Available: true}); !strings.Contains(got, "No services") {
		t.Fatalf("expected no-services message, got %q", got)
	}
}

func TestRenderFailedRunShowsFullErrorAndWrapsEvents(t *testing.T) {
	const width = 80
	started := time.Date(2026, 12, 10, 10, 42, 33, 0, time.UTC)

	longError := "failed to apply service specs: orch apply returned error: Module 'cephadm' " +
		"reported a backend exception while scheduling daemons across the declared placement hosts UNIQUE_ERROR_TAIL"
	longEvent := "transient readiness check error: ceph orch ls query failed: mgr command timed " +
		"out waiting for the orchestrator backend to respond after several retries WRAPPED_EVENT_TAIL"

	snapshot := &runstate.Snapshot{
		Layout: runstate.NewLayout("/tmp", "fsid-xyz"),
		State: &runstate.State{
			RunID:     "20261210-104233-dead",
			FSID:      "fsid-xyz",
			PID:       1234,
			Status:    runstate.StatusFailed,
			CreatedAt: started,
			UpdatedAt: started.Add(30 * time.Second),
			Error:     longError,
			Stages: []runstate.Stage{
				{Name: "apply", Status: runstate.StageFailed, ElapsedMS: 1200, Summary: "orch apply failed"},
			},
		},
		Events: []runstate.Event{
			{TS: started, Level: "warn", Stage: "readiness", Message: longEvent},
		},
	}

	out := renderText(snapshot, nil, renderOptions{width: width})

	if !strings.Contains(out, "\nError\n") {
		t.Fatalf("expected a dedicated Error block:\n%s", out)
	}
	// The full failure message survives untruncated (both ends present).
	if !strings.Contains(out, "failed to apply service specs") || !strings.Contains(out, "UNIQUE_ERROR_TAIL") {
		t.Fatalf("expected the full untruncated error:\n%s", out)
	}
	// The full event message survives untruncated too.
	if !strings.Contains(out, "WRAPPED_EVENT_TAIL") {
		t.Fatalf("expected the full untruncated event message:\n%s", out)
	}
	// Nothing in the Error block or events was ellipsis-clipped.
	if strings.Contains(out, "…") {
		t.Fatalf("expected no ellipsis truncation anywhere:\n%s", out)
	}
	// Everything wrapped to the terminal width (both error and event were longer).
	if got := maxLineWidth(out); got > width {
		t.Fatalf("expected all lines wrapped within width %d, widest was %d:\n%s", width, got, out)
	}
	// The failed stage row keeps a concise, single-line summary; the full text is in
	// the Error block, not the table.
	if !strings.Contains(out, "orch apply failed") {
		t.Fatalf("expected a concise failed stage summary in the table:\n%s", out)
	}
}

func TestRenderHeaderOmitsPIDForCompletedRun(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Status = runstate.StatusSucceeded
	snapshot.WorkerAlive = false
	snapshot.State.Stages = []runstate.Stage{{Name: "readiness", Status: runstate.StageDone}}

	out := renderText(snapshot, nil, renderOptions{width: 100})
	if strings.Contains(out, "pid ") {
		t.Fatalf("completed run should not show pid:\n%s", out)
	}
	if !strings.Contains(out, "SUCCEEDED") {
		t.Fatalf("expected SUCCEEDED status:\n%s", out)
	}
}

func TestRenderLiveProbeFailedNote(t *testing.T) {
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{{Name: "readiness", Status: runstate.StageRunning}}

	out := renderText(snapshot, nil, renderOptions{width: 100, liveFailed: true})
	if !strings.Contains(out, "live cluster probe failed or timed out") {
		t.Fatalf("expected a live-probe-failed note:\n%s", out)
	}
	// And no latency noise in normal (non-verbose) output.
	if strings.Contains(out, "rados probe") {
		t.Fatalf("did not expect probe latency note without --verbose:\n%s", out)
	}
}
