package main

import (
	"path/filepath"
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

// TestExampleManifestsParseAndValidate guards the shipped examples against schema drift: the split
// folder and the standalone Day-2 file must both load and pass provider validation offline.
func TestExampleManifestsParseAndValidate(t *testing.T) {
	cases := []struct {
		name           string
		path           string
		wantClusterRef bool // true: Day-2 (no ClusterSpec), FSID from ClusterRef
	}{
		{name: "split folder", path: filepath.Join("..", "..", "examples", "manifests")},
		{name: "standalone day2", path: filepath.Join("..", "..", "examples", "standalone", "day2-rgw.yaml"), wantClusterRef: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := manifest.LoadManifests([]string{tc.path})
			if err != nil {
				t.Fatalf("example %s failed to load: %v", tc.path, err)
			}
			if parsed.TargetFSID == "" {
				t.Fatalf("example %s has no resolvable FSID", tc.path)
			}
			if tc.wantClusterRef && parsed.ClusterSpec != nil {
				t.Fatalf("standalone example must not declare a ClusterSpec")
			}
			if !tc.wantClusterRef && parsed.ClusterSpec == nil {
				t.Fatalf("split folder example must declare a ClusterSpec")
			}
			// Providers must accept every declared logical resource.
			if err := resourceRegistry().Validate(parsed.Resources, parsed); err != nil {
				t.Fatalf("example %s failed provider validation: %v", tc.path, err)
			}
			if manifestIsEmpty(parsed) {
				t.Fatalf("example %s should not be empty", tc.path)
			}
		})
	}
}

// TestExampleRGWSubfolderValidatesWithBucketsBeforeUsers exercises the Day-2 resource-only path: the
// rgw/ subfolder loads bucket documents (buckets.yaml) lexically before their owners (users.yaml) and
// must still validate cleanly, proving cross-resource validation is order-independent.
func TestExampleRGWSubfolderValidatesWithBucketsBeforeUsers(t *testing.T) {
	dir := filepath.Join("..", "..", "examples", "manifests", "rgw")
	parsed, err := manifest.LoadManifests([]string{dir})
	if err != nil {
		t.Fatalf("rgw subfolder failed to load: %v", err)
	}
	if parsed.ClusterSpec != nil {
		t.Fatal("rgw subfolder must not contain a ClusterSpec")
	}

	// Confirm the alphabetical hazard is real: a bucket document is collected before its owner user.
	firstBucket, firstUser := -1, -1
	for i, r := range parsed.Resources {
		switch r.Kind {
		case "RGWBucket":
			if firstBucket == -1 {
				firstBucket = i
			}
		case "RGWUser":
			if firstUser == -1 {
				firstUser = i
			}
		}
	}
	if firstBucket == -1 || firstUser == -1 || firstBucket >= firstUser {
		t.Fatalf("expected a bucket to appear before the standalone user (buckets.yaml < users.yaml): bucket=%d user=%d", firstBucket, firstUser)
	}

	if err := resourceRegistry().Validate(parsed.Resources, parsed); err != nil {
		t.Fatalf("rgw subfolder failed provider validation despite valid ordering: %v", err)
	}
}
