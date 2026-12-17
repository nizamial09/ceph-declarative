//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// cluster captures the identity of the cluster under test, generated fresh per run.
type cluster struct {
	fsid     string
	hostname string // short hostname of the target VM, as cephadm registers it
	monIP    string
	image    string // optional ClusterSpec image override
	rgwID    string // rgw service_id
}

// imageLine returns the indented `image:` line for a ClusterSpec, or empty when unset.
func (c cluster) imageLine() string {
	if strings.TrimSpace(c.image) == "" {
		return ""
	}
	return fmt.Sprintf("  image: %q\n", c.image)
}

// clusterSpecDoc is a single-node Day-0 ClusterSpec. dashboardPassword is embedded under
// bootstrap_options so the secret-redaction subtest can assert it never reaches persisted state.
func (c cluster) clusterSpecDoc(dashboardPassword string) string {
	return "" +
		"kind: ClusterSpec\n" +
		"spec:\n" +
		fmt.Sprintf("  fsid: %q\n", c.fsid) +
		c.imageLine() +
		"  bootstrap_host:\n" +
		fmt.Sprintf("    hostname: %q\n", c.hostname) +
		fmt.Sprintf("    mon_ip: %q\n", c.monIP) +
		"  bootstrap_options:\n" +
		"    skip_monitoring_stack: true\n" +
		"    single_host_defaults: true\n" +
		fmt.Sprintf("    initial_dashboard_password: %q\n", dashboardPassword) +
		"  config:\n" +
		"    global:\n" +
		"      osd_pool_default_size: \"1\"\n" +
		"      osd_pool_default_min_size: \"1\"\n" +
		"    mon:\n" +
		"      mon_allow_pool_size_one: \"true\"\n"
}

// hostDoc declares the bootstrap VM as a schedulable host (service_type: host).
func (c cluster) hostDoc() string {
	return "" +
		"service_type: host\n" +
		fmt.Sprintf("hostname: %q\n", c.hostname) +
		fmt.Sprintf("addr: %q\n", c.monIP) +
		"labels: [\"_admin\", \"osd\", \"rgw\"]\n"
}

// osdDoc is an all-available-devices drive group.
func osdDoc() string {
	return "" +
		"service_type: osd\n" +
		"service_id: \"e2e_drive_group\"\n" +
		"placement:\n" +
		"  host_pattern: '*'\n" +
		"spec:\n" +
		"  data_devices:\n" +
		"    all: true\n"
}

// rgwServiceDoc is a single-daemon RGW gateway.
func (c cluster) rgwServiceDoc() string {
	return "" +
		"service_type: rgw\n" +
		fmt.Sprintf("service_id: %q\n", c.rgwID) +
		"placement:\n" +
		"  count: 1\n"
}

// rgwResourcesDoc declares one account, one account-root user, one standalone user, and one bucket.
func (c cluster) rgwResourcesDoc(bucketName string) string {
	return "" +
		"kind: RGWAccount\n" +
		"spec:\n" +
		"  id: \"RGW00000000000000001\"\n" +
		"  name: \"e2e-analytics\"\n" +
		"  email: \"e2e-acct@example.com\"\n" +
		"  max_users: 10\n" +
		"  max_buckets: 100\n" +
		"---\n" +
		"kind: RGWAccountUser\n" +
		"spec:\n" +
		"  uid: \"e2e-root\"\n" +
		"  display_name: \"e2e-root\"\n" +
		"  account_id: \"RGW00000000000000001\"\n" +
		"  account_root: true\n" +
		"  email: \"e2e-root@example.com\"\n" +
		"---\n" +
		"kind: RGWUser\n" +
		"spec:\n" +
		"  uid: \"e2e-user\"\n" +
		"  display_name: \"E2E user\"\n" +
		"  email: \"e2e@example.com\"\n" +
		"  generate_key: true\n" +
		fmt.Sprintf("  service_id: %q\n", c.rgwID) +
		"---\n" +
		c.bucketDoc(bucketName, "e2e-user")
}

// bucketDoc is a standalone RGWBucket owned by owner.
func (c cluster) bucketDoc(name, owner string) string {
	return "" +
		"kind: RGWBucket\n" +
		"spec:\n" +
		fmt.Sprintf("  name: %q\n", name) +
		fmt.Sprintf("  owner: %q\n", owner) +
		fmt.Sprintf("  service_id: %q\n", c.rgwID)
}

// fullDay0Files returns the complete single-node bootstrap manifest set.
func (c cluster) fullDay0Files(dashboardPassword, bucketName string) map[string]string {
	return map[string]string{
		"00-cluster.yaml":  c.clusterSpecDoc(dashboardPassword),
		"10-host.yaml":     c.hostDoc(),
		"20-services.yaml": osdDoc() + "---\n" + c.rgwServiceDoc(),
		"30-rgw.yaml":      c.rgwResourcesDoc(bucketName),
	}
}

// day2BucketFiles returns a Day-2-only manifest (no ClusterSpec/ClusterRef) adding one bucket.
func (c cluster) day2BucketFiles(bucketName string) map[string]string {
	return map[string]string{
		"day2-bucket.yaml": c.bucketDoc(bucketName, "e2e-user"),
	}
}

// --- JSON shapes (mirror the real --json tags; see internal/plan and internal/runstate) ---

type planSummary struct {
	Create    int `json:"create"`
	Configure int `json:"configure"`
	Noop      int `json:"noop"`
	Unknown   int `json:"unknown"`
}

type planKindSummary struct {
	Stage     string `json:"stage"`
	Provider  string `json:"provider"`
	Kind      string `json:"kind"`
	Create    int    `json:"create"`
	Configure int    `json:"configure"`
	Noop      int    `json:"noop"`
	Unknown   int    `json:"unknown"`
}

type planResult struct {
	TargetFSID    string            `json:"target_fsid"`
	ClusterExists bool              `json:"cluster_exists"`
	Summary       planSummary       `json:"summary"`
	Breakdown     []planKindSummary `json:"breakdown"`
}

type statusStage struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
}

type statusState struct {
	FSID   string        `json:"fsid"`
	Status string        `json:"status"`
	Error  string        `json:"error"`
	Stages []statusStage `json:"stages"`
}

type statusDocument struct {
	State       statusState `json:"state"`
	WorkerAlive bool        `json:"worker_alive"`
	Crashed     bool        `json:"crashed"`
}

func parsePlan(t *testing.T, raw string) planResult {
	t.Helper()
	var result planResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatalf("failed to parse plan --json: %v\nraw: %s", err, raw)
	}
	return result
}

func parseStatus(t *testing.T, raw string) statusDocument {
	t.Helper()
	var doc statusDocument
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("failed to parse status --json: %v\nraw: %s", err, raw)
	}
	return doc
}
