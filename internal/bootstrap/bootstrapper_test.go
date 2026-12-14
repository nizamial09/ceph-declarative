package bootstrap

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

type fakeCommandRunner struct {
	streamingCalls       int
	capturedBinary       string
	capturedArgs         []string
	capturedConfigFile   string
	capturedConfigExists bool
}

func (runner *fakeCommandRunner) RunHostCommand(_ context.Context, _ string, _ ...string) ([]byte, error) {
	return nil, nil
}

func (runner *fakeCommandRunner) RunHostCommandStreaming(_ context.Context, _ io.Writer, _ io.Writer, binaryName string, args ...string) error {
	runner.streamingCalls++
	runner.capturedBinary = binaryName
	runner.capturedArgs = append([]string(nil), args...)

	for index, arg := range args {
		if arg == "--config" && index+1 < len(args) {
			content, err := os.ReadFile(args[index+1])
			if err == nil {
				runner.capturedConfigExists = true
				runner.capturedConfigFile = string(content)
			}
		}
	}
	return nil
}

func (runner *fakeCommandRunner) RunCephTool(_ context.Context, _ string, _ ...string) ([]byte, error) {
	return nil, nil
}

type fakeFSIDClient struct {
	liveFSID string
}

func (client *fakeFSIDClient) Close()                                            {}
func (client *fakeFSIDClient) ClusterFSID() (string, error)                      { return client.liveFSID, nil }
func (client *fakeFSIDClient) ApplyOrchestratorSpecs(_ []byte) (string, error)   { return "", nil }
func (client *fakeFSIDClient) ListOrchestratorServices(_ string) ([]byte, error) { return nil, nil }
func (client *fakeFSIDClient) ListOrchestratorHosts() ([]byte, error)            { return nil, nil }
func (client *fakeFSIDClient) ListOrchestratorDaemons(_ string) ([]byte, error)  { return nil, nil }
func (client *fakeFSIDClient) ClusterStatusJSON() ([]byte, error)                { return nil, nil }
func (client *fakeFSIDClient) SetConfigKey(_ string, _ []byte) error             { return nil }
func (client *fakeFSIDClient) GetConfigKey(_ string) ([]byte, bool, error)       { return nil, false, nil }

func TestEnsureClusterBootstrappedFreshOnOSTree(t *testing.T) {
	tempDir := t.TempDir()
	ostreeMarker := filepath.Join(tempDir, "ostree-booted")
	if err := os.WriteFile(ostreeMarker, []byte(""), 0600); err != nil {
		t.Fatalf("failed to create ostree marker: %v", err)
	}

	runner := &fakeCommandRunner{}
	bootstrapper := NewBootstrapper(runner, nil)
	bootstrapper.CephDataDir = filepath.Join(tempDir, "ceph-data")
	bootstrapper.OSTreeMarkerPath = ostreeMarker

	parsed := &manifest.ParsedManifest{
		TargetFSID: "588a44b8-db80-4573-820f-b2f4c4d0268a",
		ClusterSpec: &manifest.ClusterSpec{
			Kind: "ClusterSpec",
			Spec: manifest.ClusterSpecDetails{
				FSID:  "588a44b8-db80-4573-820f-b2f4c4d0268a",
				Image: "quay.io/ceph/ceph:v19.2.0",
				BootstrapHost: manifest.BootstrapHostConfig{
					Hostname: "ceph-node-01",
					MonIP:    "192.168.122.50",
				},
				Network: manifest.ClusterNetworkConfig{
					PublicNetwork:  "192.168.122.0/24",
					ClusterNetwork: "192.168.123.0/24",
				},
				BootstrapOptions: map[string]any{
					"skip_monitoring_stack":      true,
					"allow_insecure_registry":    true,
					"initial_dashboard_password": "password",
				},
				Config: map[string]map[string]string{
					"global": {"osd_pool_default_size": "1"},
				},
			},
		},
	}

	result, err := bootstrapper.EnsureClusterBootstrapped(context.Background(), parsed)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.AlreadyBootstrapped {
		t.Fatal("expected fresh bootstrap, got AlreadyBootstrapped=true")
	}
	if runner.streamingCalls != 1 {
		t.Fatalf("expected 1 bootstrap call, got %d", runner.streamingCalls)
	}
	if runner.capturedArgs[0] != "--image" || runner.capturedArgs[2] != "bootstrap" {
		t.Fatalf("expected --image before bootstrap subcommand, got args: %v", runner.capturedArgs)
	}
	if !slices.Contains(runner.capturedArgs, "--skip-prepare-host") {
		t.Fatalf("expected --skip-prepare-host on ostree host, got args: %v", runner.capturedArgs)
	}
	if !runner.capturedConfigExists || !strings.Contains(runner.capturedConfigFile, "public_network = 192.168.122.0/24") {
		t.Fatalf("expected temporary ceph.conf with public_network, got: %q", runner.capturedConfigFile)
	}
}

func TestEnsureClusterBootstrappedIdempotentSkip(t *testing.T) {
	tempDir := t.TempDir()
	targetFSID := "588a44b8-db80-4573-820f-b2f4c4d0268a"
	monDir := filepath.Join(tempDir, targetFSID, "mon.ceph-node-01")
	if err := os.MkdirAll(monDir, 0755); err != nil {
		t.Fatalf("failed to create fake mon dir: %v", err)
	}

	runner := &fakeCommandRunner{}
	bootstrapper := NewBootstrapper(runner, nil)
	bootstrapper.CephDataDir = tempDir

	parsed := &manifest.ParsedManifest{TargetFSID: targetFSID}

	result, err := bootstrapper.EnsureClusterBootstrapped(context.Background(), parsed)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.AlreadyBootstrapped {
		t.Fatal("expected AlreadyBootstrapped=true")
	}
	if runner.streamingCalls != 0 {
		t.Fatalf("expected 0 cephadm calls on already bootstrapped cluster, got %d", runner.streamingCalls)
	}
}

func TestEnsureClusterBootstrappedRejectsFSIDConflict(t *testing.T) {
	tempDir := t.TempDir()
	existingMonDir := filepath.Join(tempDir, "11111111-1111-1111-1111-111111111111", "mon.ceph-node-01")
	if err := os.MkdirAll(existingMonDir, 0755); err != nil {
		t.Fatalf("failed to create fake mon dir: %v", err)
	}

	runner := &fakeCommandRunner{}
	bootstrapper := NewBootstrapper(runner, nil)
	bootstrapper.CephDataDir = tempDir

	parsed := &manifest.ParsedManifest{TargetFSID: "22222222-2222-2222-2222-222222222222"}

	if _, err := bootstrapper.EnsureClusterBootstrapped(context.Background(), parsed); err == nil {
		t.Fatal("expected error when host already hosts a different cluster FSID")
	}
}

func TestVerifyLiveClusterFSID(t *testing.T) {
	client := &fakeFSIDClient{liveFSID: "588a44b8-db80-4573-820f-b2f4c4d0268a"}

	if _, err := VerifyLiveClusterFSID(client, "588a44b8-db80-4573-820f-b2f4c4d0268a"); err != nil {
		t.Fatalf("unexpected mismatch error: %v", err)
	}
	if _, err := VerifyLiveClusterFSID(client, "99999999-9999-9999-9999-999999999999"); err == nil {
		t.Fatal("expected FSID mismatch error, got nil")
	}
}
