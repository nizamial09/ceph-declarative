package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

type scaleMockClusterClient struct {
	applyCalls         atomic.Int32
	failOnCall         int32
	recordedBatchSizes []int
}

func (mock *scaleMockClusterClient) Close() {}
func (mock *scaleMockClusterClient) ClusterFSID() (string, error) {
	return "588a44b8-db80-4573-820f-b2f4c4d0268a", nil
}
func (mock *scaleMockClusterClient) ListOrchestratorServices(_ string) ([]byte, error) {
	return []byte("[]"), nil
}

func (mock *scaleMockClusterClient) ListOrchestratorHosts() ([]byte, error) {
	return []byte("[]"), nil
}
func (mock *scaleMockClusterClient) ListOrchestratorDaemons(_ string) ([]byte, error) {
	return []byte("[]"), nil
}
func (mock *scaleMockClusterClient) ClusterStatusJSON() ([]byte, error)    { return []byte("{}"), nil }
func (mock *scaleMockClusterClient) SetConfigKey(_ string, _ []byte) error { return nil }
func (mock *scaleMockClusterClient) GetConfigKey(_ string) ([]byte, bool, error) {
	return nil, false, nil
}

func (mock *scaleMockClusterClient) ApplyOrchestratorSpecs(yamlPayload []byte) (string, error) {
	callNumber := mock.applyCalls.Add(1)
	if mock.failOnCall > 0 && callNumber == mock.failOnCall {
		return "", fmt.Errorf("simulated transient mgr busy error on call %d", callNumber)
	}

	docCount := strings.Count(string(yamlPayload), "service_type:")
	mock.recordedBatchSizes = append(mock.recordedBatchSizes, docCount)
	return fmt.Sprintf("Scheduled %d specs", docCount), nil
}

func TestScale500HostsBatchedApply(t *testing.T) {
	var builder strings.Builder
	builder.WriteString("---\nkind: ClusterSpec\nspec:\n  fsid: \"588a44b8-db80-4573-820f-b2f4c4d0268a\"\n")

	for hostIndex := 1; hostIndex <= 500; hostIndex++ {
		builder.WriteString(fmt.Sprintf(
			"---\nservice_type: host\nhostname: \"ceph-node-%03d\"\naddr: \"10.0.%d.%d\"\nlabels: [\"osd\"]\n",
			hostIndex, hostIndex/256, hostIndex%256,
		))
	}
	builder.WriteString("---\nservice_type: osd\nservice_id: \"all_disks\"\nplacement:\n  label: \"osd\"\nspec:\n  data_devices:\n    all: true\n")
	builder.WriteString("---\nservice_type: rgw\nservice_id: \"prod\"\nplacement:\n  count: 6\n")

	manifestFile := filepath.Join(t.TempDir(), "scale-500-hosts.yaml")
	if err := os.WriteFile(manifestFile, []byte(builder.String()), 0600); err != nil {
		t.Fatalf("failed to write 500-host manifest: %v", err)
	}

	startParse := time.Now()
	parsed, err := manifest.LoadManifest(manifestFile)
	if err != nil {
		t.Fatalf("LoadManifest failed: %v", err)
	}
	t.Logf("Parsed 500 hosts + 2 services in %s", time.Since(startParse))

	mockClient := &scaleMockClusterClient{failOnCall: 7}
	err = ApplyHostAndServiceSpecs(context.Background(), mockClient, parsed, ApplyOptions{
		HostBatchSize: 25,
		MaxRetries:    3,
		RetryDelay:    1 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("ApplyHostAndServiceSpecs failed: %v", err)
	}

	// 500 hosts / 25 per batch = 20 host batches + 1 service batch = 21 successful calls (+1 retried call = 22 total)
	if mockClient.applyCalls.Load() != 22 {
		t.Fatalf("expected 22 total apply attempts (including 1 retry), got %d", mockClient.applyCalls.Load())
	}
	if len(mockClient.recordedBatchSizes) != 21 {
		t.Fatalf("expected 21 successful batches, got %d", len(mockClient.recordedBatchSizes))
	}
}
