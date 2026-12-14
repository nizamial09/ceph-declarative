package main

import (
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

func indexOfStage(stages []string, name string) int {
	for i, stage := range stages {
		if stage == name {
			return i
		}
	}
	return -1
}

// A manifest with only ClusterSpec + Host + Service specs yields the base five stages, with
// no "resources" row.
func TestPipelineStagesWithoutResources(t *testing.T) {
	parsed := &manifest.ParsedManifest{
		HostSpecs:    []manifest.OrchestratorDocument{{ServiceType: "host"}},
		ServiceSpecs: []manifest.OrchestratorDocument{{ServiceType: "osd"}},
	}
	stages := pipelineStages(parsed)

	if len(stages) != 5 {
		t.Fatalf("expected 5 stages, got %d (%v)", len(stages), stages)
	}
	if indexOfStage(stages, resourcesStage) != -1 {
		t.Fatalf("resources stage must be omitted when none are declared: %v", stages)
	}
	if stages[len(stages)-1] != "readiness" {
		t.Fatalf("expected deployment to end at readiness, got %v", stages)
	}
}

// A manifest with a declared logical resource appends "resources" as stage 6, after readiness.
func TestPipelineStagesWithResources(t *testing.T) {
	parsed := &manifest.ParsedManifest{
		Resources: []manifest.RawResource{{Kind: "RGWUser", DocIndex: 2}},
	}
	stages := pipelineStages(parsed)

	if len(stages) != 6 {
		t.Fatalf("expected 6 stages, got %d (%v)", len(stages), stages)
	}
	readinessIdx := indexOfStage(stages, "readiness")
	resourcesIdx := indexOfStage(stages, resourcesStage)
	if resourcesIdx == -1 || readinessIdx == -1 || resourcesIdx <= readinessIdx {
		t.Fatalf("resources stage must come after readiness: %v", stages)
	}
	if stages[len(stages)-1] != resourcesStage {
		t.Fatalf("resources must be the final stage: %v", stages)
	}
}

// The apply-stage summary is accurate for all four host/service combinations.
func TestApplyStageSummary(t *testing.T) {
	cases := []struct {
		hosts, services int
		want            string
	}{
		{1, 2, "1 host and 2 service specs applied"},
		{2, 1, "2 hosts and 1 service spec applied"},
		{1, 0, "1 host applied"},
		{3, 0, "3 hosts applied"},
		{0, 1, "1 service spec applied"},
		{0, 2, "2 service specs applied"},
	}
	for _, tc := range cases {
		if got := applyStageSummary(tc.hosts, tc.services); got != tc.want {
			t.Errorf("applyStageSummary(%d, %d) = %q, want %q", tc.hosts, tc.services, got, tc.want)
		}
	}
}

// The zero/zero combination is reported via the skip summary, never the apply summary.
func TestApplyStageSkipSummary(t *testing.T) {
	skipped := skippedStageSummaries(&manifest.ParsedManifest{})
	if skipped["apply"] != "no additional hosts or service specs declared" {
		t.Fatalf("unexpected apply skip summary: %q", skipped["apply"])
	}
}

// Skipped stages must carry a non-blank summary, and the resources stage is never listed as
// skipped (it is omitted instead).
func TestSkippedStageSummaries(t *testing.T) {
	// No orchestrator specs: apply is pre-skipped with a human-readable summary.
	empty := skippedStageSummaries(&manifest.ParsedManifest{})
	summary, ok := empty["apply"]
	if !ok {
		t.Fatalf("apply should be pre-skipped with no specs, got %v", empty)
	}
	if summary == "" {
		t.Fatal("skipped apply stage must have a non-empty summary")
	}
	if _, listed := empty[resourcesStage]; listed {
		t.Fatalf("resources must never be marked skipped (it is omitted): %v", empty)
	}

	// With specs present, apply is not skipped.
	withSpecs := skippedStageSummaries(&manifest.ParsedManifest{
		ServiceSpecs: []manifest.OrchestratorDocument{{ServiceType: "osd"}},
	})
	if _, skipped := withSpecs["apply"]; skipped {
		t.Fatalf("apply must run when specs exist, got %v", withSpecs)
	}
}
