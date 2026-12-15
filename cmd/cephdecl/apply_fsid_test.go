package main

import (
	"strings"
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

const fsidA = "588a44b8-db80-4573-820f-b2f4c4d0268a"
const fsidB = "11111111-2222-3333-4444-555555555555"

func TestResolveTargetFSID(t *testing.T) {
	cases := []struct {
		name        string
		manifestF   string
		explicit    string
		localFSIDs  []string
		localErr    error
		want        string
		wantErrText string
	}{
		{name: "manifest only", manifestF: fsidA, want: fsidA},
		{name: "explicit only", explicit: fsidA, want: fsidA},
		{name: "explicit matches manifest", manifestF: fsidA, explicit: fsidA, want: fsidA},
		{name: "explicit conflicts manifest", manifestF: fsidA, explicit: fsidB, wantErrText: "conflicting cluster FSIDs"},
		{name: "day2 single local", localFSIDs: []string{fsidA}, want: fsidA},
		{name: "day2 no local", localFSIDs: nil, wantErrText: "no local Ceph cluster"},
		{name: "day2 multiple local", localFSIDs: []string{fsidA, fsidB}, wantErrText: "multiple local Ceph clusters"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := discoverLocalClusterFSIDs
			discoverLocalClusterFSIDs = func() ([]string, error) { return tc.localFSIDs, tc.localErr }
			defer func() { discoverLocalClusterFSIDs = original }()

			parsed := &manifest.ParsedManifest{TargetFSID: tc.manifestF}
			got, err := resolveTargetFSID(parsed, tc.explicit)
			if tc.wantErrText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrText) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErrText, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("resolveTargetFSID = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestManifestIsEmpty(t *testing.T) {
	if !manifestIsEmpty(&manifest.ParsedManifest{}) {
		t.Fatal("an empty manifest must be reported empty")
	}
	if manifestIsEmpty(&manifest.ParsedManifest{Resources: []manifest.RawResource{{Kind: "RGWUser"}}}) {
		t.Fatal("a manifest with a resource is not empty")
	}
	if manifestIsEmpty(&manifest.ParsedManifest{ClusterSpec: &manifest.ClusterSpec{}}) {
		t.Fatal("a manifest with a ClusterSpec is not empty")
	}
}

func TestBootstrapSkippedWithoutClusterSpec(t *testing.T) {
	// No ClusterSpec → bootstrap is pre-marked skipped with a non-blank summary.
	day2 := &manifest.ParsedManifest{
		TargetFSID: fsidA,
		Resources:  []manifest.RawResource{{Kind: "RGWUser", DocIndex: 1}},
	}
	skipped := skippedStageSummaries(day2)
	if skipped["bootstrap"] != skipSummaryNoClusterSpec {
		t.Fatalf("expected bootstrap skip summary, got %q", skipped["bootstrap"])
	}
	// bootstrap is still listed as a stage (skipped, not omitted).
	if indexOfStage(pipelineStages(day2), "bootstrap") == -1 {
		t.Fatal("bootstrap must remain in the stage list even when skipped")
	}

	// With a ClusterSpec, bootstrap runs (not pre-skipped).
	withSpec := &manifest.ParsedManifest{ClusterSpec: &manifest.ClusterSpec{}, TargetFSID: fsidA}
	if _, ok := skippedStageSummaries(withSpec)["bootstrap"]; ok {
		t.Fatal("bootstrap must not be skipped when a ClusterSpec is present")
	}
}

func TestResolveManifestPathsDeduplicates(t *testing.T) {
	paths, err := resolveManifestPaths([]string{"a.yaml", "a.yaml", "b.yaml"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("expected 2 deduplicated paths, got %v", paths)
	}
	for _, p := range paths {
		if !strings.HasPrefix(p, "/") {
			t.Fatalf("expected absolute path, got %q", p)
		}
	}
}
