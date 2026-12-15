package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClusterRefValidAndNormalized(t *testing.T) {
	dir := t.TempDir()
	// Uppercase in the file must be normalized to lowercase in TargetFSID.
	upper := strings.ToUpper(testFSID)
	writeFile(t, filepath.Join(dir, "ref.yaml"), "kind: ClusterRef\nspec:\n  fsid: \""+upper+"\"\n---\nkind: RGWUser\nspec:\n  uid: u1\n")

	parsed, err := LoadManifests([]string{filepath.Join(dir, "ref.yaml")})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if parsed.ClusterSpec != nil {
		t.Fatal("ClusterRef must not populate ClusterSpec")
	}
	if parsed.TargetFSID != testFSID {
		t.Fatalf("expected normalized FSID %q, got %q", testFSID, parsed.TargetFSID)
	}
}

func TestClusterRefInvalidUUID(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ref.yaml")
	if err := os.WriteFile(file, []byte("kind: ClusterRef\nspec:\n  fsid: \"not-a-uuid\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadManifests([]string{file})
	if err == nil || !strings.Contains(err.Error(), "valid UUID") {
		t.Fatalf("expected invalid-UUID error, got %v", err)
	}
}

func TestClusterRefStrictUnknownField(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ref.yaml")
	if err := os.WriteFile(file, []byte("kind: ClusterRef\nspec:\n  fsid: \""+testFSID+"\"\n  bogus: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadManifests([]string{file})
	if err == nil || !strings.Contains(err.Error(), "invalid ClusterRef") {
		t.Fatalf("expected strict-decode error for unknown field, got %v", err)
	}
}

func TestMultipleIdenticalClusterRefsAllowed(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.yaml"), "kind: ClusterRef\nspec:\n  fsid: \""+testFSID+"\"\n")
	writeFile(t, filepath.Join(dir, "b.yaml"), "kind: ClusterRef\nspec:\n  fsid: \""+strings.ToUpper(testFSID)+"\"\n")

	parsed, err := LoadManifests([]string{filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml")})
	if err != nil {
		t.Fatalf("identical (case-insensitive) ClusterRefs should be allowed: %v", err)
	}
	if parsed.TargetFSID != testFSID {
		t.Fatalf("unexpected FSID: %q", parsed.TargetFSID)
	}
}

func TestConflictingClusterRefsRejected(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.yaml"), "kind: ClusterRef\nspec:\n  fsid: \""+testFSID+"\"\n")
	writeFile(t, filepath.Join(dir, "b.yaml"), "kind: ClusterRef\nspec:\n  fsid: \"11111111-2222-3333-4444-555555555555\"\n")

	_, err := LoadManifests([]string{filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml")})
	if err == nil || !strings.Contains(err.Error(), "conflicting cluster FSIDs") {
		t.Fatalf("expected FSID conflict error, got %v", err)
	}
	// Both source files are named for actionable debugging.
	if !strings.Contains(err.Error(), "a.yaml") || !strings.Contains(err.Error(), "b.yaml") {
		t.Fatalf("conflict error should name both sources: %v", err)
	}
}

func TestClusterSpecAndClusterRefConflictRejected(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.yaml"), "kind: ClusterSpec\nspec:\n  fsid: \""+testFSID+"\"\n")
	writeFile(t, filepath.Join(dir, "b.yaml"), "kind: ClusterRef\nspec:\n  fsid: \"11111111-2222-3333-4444-555555555555\"\n")

	_, err := LoadManifests([]string{filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml")})
	if err == nil || !strings.Contains(err.Error(), "conflicting cluster FSIDs") {
		t.Fatalf("expected ClusterSpec/ClusterRef conflict, got %v", err)
	}
}

func TestMultipleClusterSpecsRejectedWithSources(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.yaml"), "kind: ClusterSpec\nspec:\n  fsid: \""+testFSID+"\"\n")
	writeFile(t, filepath.Join(dir, "b.yaml"), "kind: ClusterSpec\nspec:\n  fsid: \""+testFSID+"\"\n")

	_, err := LoadManifests([]string{filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml")})
	if err == nil || !strings.Contains(err.Error(), "multiple ClusterSpec") {
		t.Fatalf("expected multiple-ClusterSpec error, got %v", err)
	}
	if !strings.Contains(err.Error(), "a.yaml") || !strings.Contains(err.Error(), "b.yaml") {
		t.Fatalf("multiple-ClusterSpec error should name both sources: %v", err)
	}
}

func TestValidateUUID(t *testing.T) {
	if _, err := ValidateUUID(testFSID); err != nil {
		t.Fatalf("valid UUID rejected: %v", err)
	}
	if got, _ := ValidateUUID(strings.ToUpper(testFSID)); got != testFSID {
		t.Fatalf("expected normalized %q, got %q", testFSID, got)
	}
	for _, bad := range []string{"", "nope", "588a44b8-db80-4573-820f"} {
		if _, err := ValidateUUID(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}
