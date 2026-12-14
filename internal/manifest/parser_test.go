package manifest

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadManifestValidMultiDoc(t *testing.T) {
	sampleYAML := `---
kind: ClusterSpec
spec:
  fsid: "588a44b8-db80-4573-820f-b2f4c4d0268a"
  image: "quay.io/ceph/ceph:v19.2.0"
  bootstrap_host:
    hostname: "ceph-node-01"
    mon_ip: "192.168.122.50"
  config:
    global:
      osd_pool_default_size: "1"
---
service_type: host
hostname: "ceph-node-01"
addr: "192.168.122.50"
labels: ["_admin", "osd", "rgw"]
---
service_type: osd
service_id: "default_drive_group"
placement:
  label: "osd"
spec:
  data_devices:
    all: true
---
service_type: rgw
service_id: "foo"
placement:
  label: "rgw"
  count: 2
spec:
  rgw_frontend_port: 8000
---
`
	manifestFile := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(manifestFile, []byte(sampleYAML), 0600); err != nil {
		t.Fatalf("failed to write test manifest: %v", err)
	}

	parsed, err := LoadManifest(manifestFile)
	if err != nil {
		t.Fatalf("LoadManifest returned unexpected error: %v", err)
	}

	if parsed.TargetFSID != "588a44b8-db80-4573-820f-b2f4c4d0268a" {
		t.Fatalf("unexpected TargetFSID: %s", parsed.TargetFSID)
	}
	if len(parsed.HostSpecs) != 1 {
		t.Fatalf("expected 1 HostSpec, got %d", len(parsed.HostSpecs))
	}
	if len(parsed.ServiceSpecs) != 2 {
		t.Fatalf("expected 2 ServiceSpecs, got %d", len(parsed.ServiceSpecs))
	}
	rgwServices := parsed.ServicesByType("rgw")
	if len(rgwServices) != 1 || rgwServices[0].ServiceName != "rgw.foo" || rgwServices[0].PlacementCount != 2 {
		t.Fatalf("unexpected RGW services: %+v", rgwServices)
	}
	if len(parsed.Resources) != 0 {
		t.Fatalf("expected no generic resources, got %+v", parsed.Resources)
	}
}

func TestExpectedHosts(t *testing.T) {
	cases := []struct {
		name  string
		input *ParsedManifest
		want  []string
	}{
		{
			name: "bootstrap only, no host specs",
			input: &ParsedManifest{
				ClusterSpec: &ClusterSpec{Spec: ClusterSpecDetails{BootstrapHost: BootstrapHostConfig{Hostname: "ceph"}}},
			},
			want: []string{"ceph"},
		},
		{
			name: "bootstrap host plus one distinct host spec",
			input: &ParsedManifest{
				ClusterSpec: &ClusterSpec{Spec: ClusterSpecDetails{BootstrapHost: BootstrapHostConfig{Hostname: "ceph"}}},
				HostSpecs:   []OrchestratorDocument{{ServiceType: "host", Hostname: "ceph2"}},
			},
			want: []string{"ceph", "ceph2"},
		},
		{
			name: "bootstrap host duplicated in a host spec is deduplicated",
			input: &ParsedManifest{
				ClusterSpec: &ClusterSpec{Spec: ClusterSpecDetails{BootstrapHost: BootstrapHostConfig{Hostname: "ceph"}}},
				HostSpecs: []OrchestratorDocument{
					{ServiceType: "host", Hostname: "ceph"},
					{ServiceType: "host", Hostname: "ceph2"},
				},
			},
			want: []string{"ceph", "ceph2"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.input.ExpectedHosts()
			if len(got) != len(tc.want) {
				t.Fatalf("ExpectedHosts() = %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("ExpectedHosts() = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestLoadManifestCollectsGenericResources(t *testing.T) {
	sampleYAML := `---
kind: ClusterSpec
spec:
  fsid: "588a44b8-db80-4573-820f-b2f4c4d0268a"
---
kind: RGWUser
spec:
  uid: "analytics"
---
kind: CephFSVolume
spec:
  name: "shared"
---
`
	manifestFile := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(manifestFile, []byte(sampleYAML), 0600); err != nil {
		t.Fatalf("failed to write test manifest: %v", err)
	}

	parsed, err := LoadManifest(manifestFile)
	if err != nil {
		t.Fatalf("LoadManifest returned unexpected error: %v", err)
	}

	if len(parsed.Resources) != 2 {
		t.Fatalf("expected 2 generic resources, got %d (%+v)", len(parsed.Resources), parsed.Resources)
	}
	// Order is preserved; DocIndex is the 1-based position within the file.
	if parsed.Resources[0].Kind != "RGWUser" || parsed.Resources[0].DocIndex != 2 {
		t.Fatalf("unexpected first resource: %+v", parsed.Resources[0])
	}
	if parsed.Resources[1].Kind != "CephFSVolume" || parsed.Resources[1].DocIndex != 3 {
		t.Fatalf("unexpected second resource: %+v", parsed.Resources[1])
	}
	// The raw YAML must be preserved for the provider to interpret.
	if len(parsed.Resources[0].RawYAML) == 0 {
		t.Fatal("expected raw YAML bytes to be preserved")
	}
}

func TestLoadManifestRejectsKindAndServiceType(t *testing.T) {
	sampleYAML := `---
kind: RGWUser
service_type: rgw
spec:
  uid: "analytics"
`
	manifestFile := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(manifestFile, []byte(sampleYAML), 0600); err != nil {
		t.Fatalf("failed to write test manifest: %v", err)
	}

	if _, err := LoadManifest(manifestFile); err == nil {
		t.Fatal("expected error for a document with both kind and service_type")
	}
}
