package manifest

import (
	"path/filepath"
	"strings"
	"testing"
)

// validClusterSpec is a minimal, well-formed ClusterSpec document used as the baseline for the
// strict-decode cases below.
const validClusterSpec = "kind: ClusterSpec\n" +
	"spec:\n" +
	"  fsid: \"" + testFSID + "\"\n" +
	"  image: quay.io/ceph/ceph:v19\n" +
	"  bootstrap_host:\n" +
	"    hostname: node-01\n" +
	"    mon_ip: 192.168.1.10\n" +
	"  network:\n" +
	"    public_network: 192.168.1.0/24\n" +
	"    cluster_network: 192.168.2.0/24\n"

func TestClusterSpecValidDecodes(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "cluster.yaml"), validClusterSpec)

	parsed, err := LoadManifests([]string{filepath.Join(dir, "cluster.yaml")})
	if err != nil {
		t.Fatalf("unexpected error on a valid ClusterSpec: %v", err)
	}
	if parsed.ClusterSpec == nil || parsed.TargetFSID != testFSID {
		t.Fatalf("expected ClusterSpec with FSID %q, got %+v", testFSID, parsed.ClusterSpec)
	}
	// bootstrap_options and config remain free-form maps under strict decoding.
	writeFile(t, filepath.Join(dir, "opts.yaml"), validClusterSpec+
		"  bootstrap_options:\n    allow-fqdn-hostname: true\n  config:\n    global:\n      osd_pool_default_size: \"3\"\n")
	if _, err := LoadManifests([]string{filepath.Join(dir, "opts.yaml")}); err != nil {
		t.Fatalf("free-form bootstrap_options/config must still decode: %v", err)
	}
}

func TestClusterSpecStrictRejectsUnknownFields(t *testing.T) {
	cases := []struct {
		name  string
		line  string
		field string
	}{
		{"misspelled top-level image", "  imagee: quay.io/ceph/ceph:v19\n", "imagee"},
		{"misspelled mon_ip in bootstrap_host", "  bootstrap_host:\n    mon_ipp: 192.168.1.10\n", "mon_ipp"},
		{"misspelled cluster_network", "  network:\n    cluster_netowrk: 192.168.2.0/24\n", "cluster_netowrk"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			doc := "kind: ClusterSpec\nspec:\n  fsid: \"" + testFSID + "\"\n" + tc.line
			writeFile(t, filepath.Join(dir, "cluster.yaml"), doc)

			// Load via the directory so the error attributes the offending field to its file.
			_, err := LoadManifests([]string{dir})
			if err == nil {
				t.Fatalf("expected strict-decode error for unknown field %q", tc.field)
			}
			if !strings.Contains(err.Error(), "invalid ClusterSpec") {
				t.Fatalf("expected 'invalid ClusterSpec' error, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("error should name the offending field %q, got %v", tc.field, err)
			}
			if !strings.Contains(err.Error(), "cluster.yaml") {
				t.Fatalf("error should reference the source file, got %v", err)
			}
		})
	}
}
