package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testFSID = "588a44b8-db80-4573-820f-b2f4c4d0268a"

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestLoadManifestsDirectoryOrderingAndFiltering(t *testing.T) {
	dir := t.TempDir()
	// Declared out of lexical order on purpose; collection must sort them.
	writeFile(t, filepath.Join(dir, "cluster.yaml"), "kind: ClusterSpec\nspec:\n  fsid: \""+testFSID+"\"\n")
	writeFile(t, filepath.Join(dir, "rgw", "users.yaml"), "kind: RGWUser\nspec:\n  uid: u1\n")
	writeFile(t, filepath.Join(dir, "rgw", "buckets.yaml"), "kind: RGWBucket\nspec:\n  name: b1\n")
	writeFile(t, filepath.Join(dir, "services.yml"), "service_type: rgw\nservice_id: foo\n")
	// Noise that must be ignored.
	writeFile(t, filepath.Join(dir, "README.md"), "# not a manifest\n")
	writeFile(t, filepath.Join(dir, ".hidden.yaml"), "kind: RGWUser\nspec:\n  uid: hidden\n")
	writeFile(t, filepath.Join(dir, ".git", "config.yaml"), "kind: RGWUser\nspec:\n  uid: git\n")
	writeFile(t, filepath.Join(dir, "notes.txt"), "ignore me\n")

	parsed, err := LoadManifests([]string{dir})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// README.md, .hidden.yaml, .git/, notes.txt are all skipped; only the 4 YAML docs load.
	if parsed.ClusterSpec == nil {
		t.Fatal("expected ClusterSpec to load")
	}
	if len(parsed.ServiceSpecs) != 1 {
		t.Fatalf("expected 1 service spec, got %d", len(parsed.ServiceSpecs))
	}
	if len(parsed.Resources) != 2 {
		t.Fatalf("expected 2 resources (RGWUser, RGWBucket), got %d", len(parsed.Resources))
	}
	// buckets.yaml sorts before users.yaml, so the bucket resource is collected first.
	if parsed.Resources[0].Kind != "RGWBucket" || parsed.Resources[1].Kind != "RGWUser" {
		t.Fatalf("unexpected resource order: %+v", parsed.Resources)
	}
	// Hidden/non-YAML content never leaks in.
	for _, r := range parsed.Resources {
		if r.Kind == "RGWUser" && strings.Contains(string(r.RawYAML), "hidden") {
			t.Fatal("hidden dotfile was loaded")
		}
		if r.Kind == "RGWUser" && strings.Contains(string(r.RawYAML), "git") {
			t.Fatal("hidden directory was walked")
		}
	}
}

func TestLoadManifestsEmptyDirectoryError(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "README.md"), "# docs only\n")
	_, err := LoadManifests([]string{dir})
	if err == nil || !strings.Contains(err.Error(), "no .yaml or .yml files") {
		t.Fatalf("expected empty-directory error, got %v", err)
	}
}

func TestLoadManifestsMissingPathError(t *testing.T) {
	_, err := LoadManifests([]string{filepath.Join(t.TempDir(), "does-not-exist.yaml")})
	if err == nil || !strings.Contains(err.Error(), "unable to access path") {
		t.Fatalf("expected missing-path error, got %v", err)
	}
}

func TestLoadManifestsDeduplicatesPaths(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "cluster.yaml")
	writeFile(t, file, "kind: ClusterSpec\nspec:\n  fsid: \""+testFSID+"\"\n---\nkind: RGWUser\nspec:\n  uid: u1\n")

	// Same file passed twice, plus the directory that also contains it: still loaded once.
	parsed, err := LoadManifests([]string{file, file, dir})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(parsed.Resources) != 1 {
		t.Fatalf("expected the RGWUser to load exactly once, got %d", len(parsed.Resources))
	}
}

func TestLoadManifestsMultiFileSourceAttribution(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.yaml"), "kind: ClusterSpec\nspec:\n  fsid: \""+testFSID+"\"\n")
	// b.yaml has a document with neither kind nor service_type → error names the file.
	writeFile(t, filepath.Join(dir, "b.yaml"), "foo: bar\n")

	_, err := LoadManifests([]string{filepath.Join(dir, "a.yaml"), filepath.Join(dir, "b.yaml")})
	if err == nil {
		t.Fatal("expected an error for the malformed document")
	}
	if !strings.Contains(err.Error(), "b.yaml") || !strings.Contains(err.Error(), "document 1") {
		t.Fatalf("error should attribute the file and document position: %v", err)
	}
}

func TestLoadManifestsTracksSourceFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "svc.yaml"), "service_type: rgw\nservice_id: foo\n")
	writeFile(t, filepath.Join(dir, "res.yaml"), "kind: RGWUser\nspec:\n  uid: u1\n")

	parsed, err := LoadManifests([]string{filepath.Join(dir, "svc.yaml"), filepath.Join(dir, "res.yaml")})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(parsed.ServiceSpecs[0].SourceFile, "svc.yaml") {
		t.Fatalf("service SourceFile not tracked: %q", parsed.ServiceSpecs[0].SourceFile)
	}
	if !strings.Contains(parsed.Resources[0].SourceFile, "res.yaml") {
		t.Fatalf("resource SourceFile not tracked: %q", parsed.Resources[0].SourceFile)
	}
}
