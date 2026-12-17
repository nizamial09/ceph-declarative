//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fsidArg renders the optional --fsid flag; an empty fsid exercises discovery/auto-resolution.
func fsidArg(fsid string) string {
	if strings.TrimSpace(fsid) == "" {
		return ""
	}
	return "--fsid " + fsid
}

// TestE2E is the single ordered entry point. Cluster-dependent subtests are skipped if the real
// bootstrap (subtest 03) does not succeed.
func TestE2E(t *testing.T) {
	c := loadConfig(t)
	t.Cleanup(func() {
		if t.Failed() {
			c.dumpDiagnostics(withTimeout(t, context.Background(), shortSSHTimeout), t)
		}
	})

	cl := cluster{
		fsid:  newUUID(t),
		monIP: c.monIP,
		image: c.image,
		rgwID: "e2e",
	}
	cl.hostname = c.mustSSH(withTimeout(t, context.Background(), shortSSHTimeout), t, "hostname -s")
	t.Logf("target VM hostname=%q mon_ip=%q fsid=%q", cl.hostname, cl.monIP, cl.fsid)

	day0Bucket := "e2e-bucket-1"
	day2Bucket := "e2e-day2-bucket"

	if !t.Run("01_InstallAndPreFlight", func(t *testing.T) {
		subtestInstallAndPreFlight(t, c, cl)
	}) {
		t.Fatal("install/pre-flight failed; aborting the suite")
	}

	t.Run("02_BootstrapFailureSecretRedaction", func(t *testing.T) {
		subtestBootstrapFailureRedaction(t, c, cl)
	})

	bootstrapped := t.Run("03_Day0BootstrapAndRGW", func(t *testing.T) {
		subtestDay0Bootstrap(t, c, cl, day0Bucket)
	})
	if !bootstrapped {
		t.Log("Day-0 bootstrap failed; skipping cluster-dependent subtests (04-06)")
		return
	}

	t.Run("04_IdempotentPlanAndDay2Additive", func(t *testing.T) {
		subtestIdempotentAndDay2(t, c, cl, day0Bucket, day2Bucket)
	})

	t.Run("05_ExternalClusterDiscovery", func(t *testing.T) {
		subtestExternalDiscovery(t, c, cl, day2Bucket)
	})

	t.Run("06_TerraformWrapper", func(t *testing.T) {
		subtestTerraform(t, c, cl)
	})

	if !c.keepCluster {
		teardownCluster(t, c, cl)
	}
}

func subtestInstallAndPreFlight(t *testing.T, c config, cl cluster) {
	ctx := withTimeout(t, context.Background(), longOpTimeout)
	c.installCephdecl(ctx, t)

	// Strict-decode rejection: an unknown ClusterSpec key must fail pre-flight before any work.
	badSpec := "kind: ClusterSpec\nspec:\n" +
		fmt.Sprintf("  fsid: %q\n", cl.fsid) +
		fmt.Sprintf("  bootstrap_host:\n    hostname: %q\n    mon_ip: %q\n", cl.hostname, cl.monIP) +
		"  mon_ipp: 1.2.3.4\n"
	badDir := c.pushManifestDir(ctx, t, map[string]string{"bad.yaml": badSpec})
	rejected := c.ssh(ctx, fmt.Sprintf("%scephdecl plan -f %q --json", c.sudo(), badDir))
	if rejected.exitCode == 0 {
		t.Fatalf("expected non-zero exit for an unknown ClusterSpec field, got 0\nstdout: %s", rejected.stdout)
	}
	combined := rejected.stdout + rejected.stderr
	if !strings.Contains(combined, "mon_ipp") {
		t.Fatalf("expected the error to mention the unknown field 'mon_ipp', got:\n%s", combined)
	}

	// Day-0 plan on the valid manifest: no cluster yet, everything is a create, and nothing is written.
	day0Dir := c.pushManifestDir(ctx, t, cl.fullDay0Files("e2e-day0-pw", "e2e-bucket-1"))
	planRaw := c.mustSSH(ctx, t, fmt.Sprintf("%scephdecl plan -f %q --json", c.sudo(), day0Dir))
	result := parsePlan(t, planRaw)

	if result.ClusterExists {
		t.Fatalf("Day-0 plan must report cluster_exists=false, got true")
	}
	if result.Summary.Create <= 0 {
		t.Fatalf("Day-0 plan must have summary.create > 0, got %+v", result.Summary)
	}
	if result.Summary.Noop != 0 {
		t.Fatalf("Day-0 plan must have no noops, got %+v", result.Summary)
	}
	if !breakdownHasKind(result.Breakdown, "ClusterSpec") {
		t.Fatalf("Day-0 breakdown must include ClusterSpec, got %+v", result.Breakdown)
	}
	for _, kind := range []string{"RGWAccount", "RGWUser", "RGWBucket"} {
		if !breakdownHasKind(result.Breakdown, kind) {
			t.Fatalf("Day-0 breakdown must include %s, got %+v", kind, result.Breakdown)
		}
	}
	c.assertNoRunState(ctx, t, "after Day-0 plan")
}

func subtestBootstrapFailureRedaction(t *testing.T, c config, cl cluster) {
	ctx := withTimeout(t, context.Background(), longOpTimeout)

	// A separate FSID and a deliberately invalid image so cephadm bootstrap fails, carrying the
	// sentinel dashboard password on its argv.
	failCluster := cl
	failCluster.fsid = newUUID(t)
	failCluster.image = "quay.io/ceph/ceph:v0-nonexistent-e2e"
	failDir := c.pushManifestDir(ctx, t, map[string]string{
		"00-cluster.yaml": failCluster.clusterSpecDoc(sentinelSecret),
	})

	c.mustSSH(ctx, t, fmt.Sprintf("%scephdecl apply -f %q %s", c.sudo(), failDir, fsidArg(failCluster.fsid)))
	watchExit := c.ssh(ctx, fmt.Sprintf("%scephdecl status --watch %s", c.sudo(), fsidArg(failCluster.fsid))).exitCode
	if watchExit == 0 {
		t.Fatalf("expected the failed bootstrap to make `status --watch` exit non-zero")
	}

	// State root must be locked down to 0700.
	perms := c.mustSSH(ctx, t, fmt.Sprintf("%sstat -c %%a %s", c.sudo(), stateRoot))
	if perms != "700" {
		t.Fatalf("expected %s to be mode 700, got %q", stateRoot, perms)
	}

	// The sentinel secret must appear NOWHERE in persisted state.
	grep := c.ssh(ctx, fmt.Sprintf("%sgrep -rF %q %s", c.sudo(), sentinelSecret, stateRoot))
	if grep.exitCode == 0 {
		t.Fatalf("sentinel secret leaked into %s:\n%s", stateRoot, grep.stdout)
	}
	statusRaw := c.mustSSH(ctx, t, fmt.Sprintf("%scephdecl status --json %s", c.sudo(), fsidArg(failCluster.fsid)))
	if strings.Contains(statusRaw, sentinelSecret) {
		t.Fatalf("sentinel secret leaked into status --json output")
	}
	failStatus := parseStatus(t, statusRaw)
	if failStatus.State.Status != "failed" {
		t.Fatalf("expected run status 'failed', got %q", failStatus.State.Status)
	}

	// Clean up the failed run state before the real bootstrap. The failed FSID never created a live
	// cluster (image pull failed), so removing cephdecl state is sufficient.
	c.mustSSH(ctx, t, fmt.Sprintf("%srm -rf %s", c.sudo(), stateRoot))
}

func subtestDay0Bootstrap(t *testing.T, c config, cl cluster, bucketName string) {
	ctx := withTimeout(t, context.Background(), longOpTimeout)

	day0Dir := c.pushManifestDir(ctx, t, cl.fullDay0Files("e2e-day0-pw", bucketName))
	c.mustSSH(ctx, t, fmt.Sprintf("%scephdecl apply -f %q %s", c.sudo(), day0Dir, fsidArg(cl.fsid)))

	if exit := c.ssh(ctx, fmt.Sprintf("%scephdecl status --watch %s", c.sudo(), fsidArg(cl.fsid))).exitCode; exit != 0 {
		c.dumpDiagnostics(ctx, t)
		t.Fatalf("bootstrap run did not converge: `status --watch` exited %d", exit)
	}

	status := c.statusJSONFor(ctx, t, cl.fsid)
	if status.State.Status != "succeeded" {
		t.Fatalf("expected final status 'succeeded', got %q", status.State.Status)
	}

	// Independent verification against the live cluster.
	liveFSID := c.cephadmShell(ctx, t, "ceph fsid")
	if strings.TrimSpace(liveFSID) != cl.fsid {
		t.Fatalf("live cluster FSID %q does not match manifest FSID %q", liveFSID, cl.fsid)
	}
	c.cephadmShell(ctx, t, fmt.Sprintf("radosgw-admin bucket stats --bucket %s", bucketName))
}

func subtestIdempotentAndDay2(t *testing.T, c config, cl cluster, day0Bucket, day2Bucket string) {
	ctx := withTimeout(t, context.Background(), longOpTimeout)

	// Re-planning the exact Day-0 manifest against the live cluster must be a pure no-op.
	day0Dir := c.pushManifestDir(ctx, t, cl.fullDay0Files("e2e-day0-pw", day0Bucket))
	same := parsePlan(t, c.mustSSH(ctx, t, fmt.Sprintf("%scephdecl plan -f %q --json %s", c.sudo(), day0Dir, fsidArg(cl.fsid))))
	if !same.ClusterExists {
		t.Fatalf("idempotent plan must report cluster_exists=true")
	}
	if same.Summary.Create != 0 || same.Summary.Configure != 0 {
		t.Fatalf("idempotent plan must have create=0 and configure=0, got %+v", same.Summary)
	}
	if same.Summary.Noop <= 0 {
		t.Fatalf("idempotent plan must have noop > 0, got %+v", same.Summary)
	}

	// Day-2 additive: a new bucket, no ClusterSpec/ClusterRef, FSID resolved from discovery.
	day2Dir := c.pushManifestDir(ctx, t, cl.day2BucketFiles(day2Bucket))
	day2Plan := parsePlan(t, c.mustSSH(ctx, t, fmt.Sprintf("%scephdecl plan -f %q --json %s", c.sudo(), day2Dir, fsidArg(cl.fsid))))
	if day2Plan.Summary.Create != 1 {
		t.Fatalf("Day-2 plan must have exactly 1 create, got %+v", day2Plan.Summary)
	}

	c.mustSSH(ctx, t, fmt.Sprintf("%scephdecl apply -f %q %s", c.sudo(), day2Dir, fsidArg(cl.fsid)))
	if exit := c.ssh(ctx, fmt.Sprintf("%scephdecl status --watch %s", c.sudo(), fsidArg(cl.fsid))).exitCode; exit != 0 {
		c.dumpDiagnostics(ctx, t)
		t.Fatalf("Day-2 apply did not converge: `status --watch` exited %d", exit)
	}

	// Both the new and original buckets must exist.
	c.cephadmShell(ctx, t, fmt.Sprintf("radosgw-admin bucket stats --bucket %s", day2Bucket))
	c.cephadmShell(ctx, t, fmt.Sprintf("radosgw-admin bucket stats --bucket %s", day0Bucket))
}

func subtestExternalDiscovery(t *testing.T, c config, cl cluster, day2Bucket string) {
	ctx := withTimeout(t, context.Background(), longOpTimeout)

	// Move cephdecl's own run state aside so the cluster looks externally bootstrapped. The live
	// Ceph cluster (/var/lib/ceph/<fsid>, /etc/ceph/ceph.conf) is left running.
	backup := c.mustSSH(ctx, t, "mktemp -d")
	c.mustSSH(ctx, t, fmt.Sprintf("%smv %s %s/cephdecl-state", c.sudo(), stateRoot, backup))
	t.Cleanup(func() {
		restoreCtx := withTimeout(t, context.Background(), shortSSHTimeout)
		// Always restore the original run state, whatever happened in this subtest.
		c.ssh(restoreCtx, fmt.Sprintf("%srm -rf %s && %smv %s/cephdecl-state %s", c.sudo(), stateRoot, c.sudo(), backup, stateRoot))
	})

	// status --json on the discovered external cluster, no --fsid.
	statusRaw := c.mustSSH(ctx, t, c.sudo()+"cephdecl status --json")
	status := parseStatus(t, statusRaw)
	if strings.TrimSpace(status.State.FSID) != cl.fsid {
		t.Fatalf("external status must report the live FSID %q, got %q", cl.fsid, status.State.FSID)
	}

	// plan --json on the Day-2 manifest, no --fsid: discovery must find the cluster.
	day2Dir := c.pushManifestDir(ctx, t, cl.day2BucketFiles(day2Bucket))
	external := parsePlan(t, c.mustSSH(ctx, t, fmt.Sprintf("%scephdecl plan -f %q --json", c.sudo(), day2Dir)))
	if !external.ClusterExists {
		t.Fatalf("external plan must report cluster_exists=true")
	}
	if strings.TrimSpace(external.TargetFSID) != cl.fsid {
		t.Fatalf("external plan must target the live FSID %q, got %q", cl.fsid, external.TargetFSID)
	}
	if external.Summary.Create != 0 {
		t.Fatalf("external plan on an already-applied manifest must have create=0, got %+v", external.Summary)
	}

	// Strict zero-side-effect: discovery must not have recreated the state root.
	c.assertStateRootAbsent(ctx, t, "after external-cluster status/plan")
}

func subtestTerraform(t *testing.T, c config, cl cluster) {
	if !c.runTerraform {
		t.Skip("E2E_RUN_TERRAFORM is not 1; skipping the Terraform wrapper subtest")
	}
	if _, err := os.Stat("/usr/bin/terraform"); err != nil {
		if _, lookErr := exec.LookPath("terraform"); lookErr != nil {
			t.Skip("terraform is not installed; skipping the Terraform wrapper subtest")
		}
	}
	ctx := withTimeout(t, context.Background(), longOpTimeout)

	workDir := t.TempDir()
	copyTerraformModule(t, "../../examples/terraform", workDir)

	// A local manifest directory (Terraform reads these locally and uploads them) adding one bucket.
	manifestDir := filepath.Join(workDir, "e2e-manifests")
	if err := os.MkdirAll(manifestDir, 0o755); err != nil {
		t.Fatalf("mkdir manifest dir: %v", err)
	}
	tfBucket := "e2e-tf-bucket"
	if err := os.WriteFile(filepath.Join(manifestDir, "tf-bucket.yaml"), []byte(cl.bucketDoc(tfBucket, "e2e-user")), 0o600); err != nil {
		t.Fatalf("write tf manifest: %v", err)
	}

	tfvars := fmt.Sprintf(""+
		"bootstrap_host       = %q\n"+
		"ssh_user             = %q\n"+
		"ssh_private_key_path = %q\n"+
		"manifest_dir         = %q\n"+
		"fsid                 = %q\n"+
		"remote_manifest_dir  = %q\n",
		c.host, c.sshUser, c.sshKey, manifestDir, cl.fsid, "/etc/cephdecl/manifests")
	if err := os.WriteFile(filepath.Join(workDir, "terraform.tfvars"), []byte(tfvars), 0o600); err != nil {
		t.Fatalf("write tfvars: %v", err)
	}

	runTerraform := func(args ...string) commandResult {
		full := append([]string{"-chdir=" + workDir}, args...)
		return runLocal(ctx, "terraform", full...)
	}

	if r := runTerraform("init", "-input=false", "-no-color"); r.exitCode != 0 {
		t.Fatalf("terraform init failed (exit %d):\n%s\n%s", r.exitCode, r.stdout, r.stderr)
	}
	t.Cleanup(func() {
		destroyCtx := withTimeout(t, context.Background(), longOpTimeout)
		runLocal(destroyCtx, "terraform", "-chdir="+workDir, "destroy", "-auto-approve", "-input=false", "-no-color")
	})

	if r := runTerraform("apply", "-auto-approve", "-input=false", "-no-color"); r.exitCode != 0 {
		t.Fatalf("terraform apply failed (exit %d):\n%s\n%s", r.exitCode, r.stdout, r.stderr)
	}

	// The bucket must exist on the live cluster after apply.
	c.cephadmShell(ctx, t, fmt.Sprintf("radosgw-admin bucket stats --bucket %s", tfBucket))

	// Idempotency: a second plan must report no changes (detailed exit code 0).
	if r := runTerraform("plan", "-detailed-exitcode", "-input=false", "-no-color"); r.exitCode != 0 {
		t.Fatalf("terraform plan was not idempotent: expected detailed exit 0, got %d:\n%s\n%s", r.exitCode, r.stdout, r.stderr)
	}

	// Destroy must not touch the Ceph cluster: the bucket and the cluster FSID survive.
	if r := runTerraform("destroy", "-auto-approve", "-input=false", "-no-color"); r.exitCode != 0 {
		t.Fatalf("terraform destroy failed (exit %d):\n%s\n%s", r.exitCode, r.stdout, r.stderr)
	}
	liveFSID := c.cephadmShell(ctx, t, "ceph fsid")
	if strings.TrimSpace(liveFSID) != cl.fsid {
		t.Fatalf("cluster FSID changed after terraform destroy: %q", liveFSID)
	}
	c.cephadmShell(ctx, t, fmt.Sprintf("radosgw-admin bucket stats --bucket %s", tfBucket))
}

// statusJSONFor fetches and parses `cephdecl status --json` for an explicit FSID.
func (c config) statusJSONFor(ctx context.Context, t *testing.T, fsid string) statusDocument {
	t.Helper()
	raw := c.mustSSH(ctx, t, fmt.Sprintf("%scephdecl status --json %s", c.sudo(), fsidArg(fsid)))
	return parseStatus(t, raw)
}

// teardownCluster best-effort removes the cephadm cluster and cephdecl state (debug opt-out via
// E2E_KEEP_CLUSTER=1). Failures here never fail the suite.
func teardownCluster(t *testing.T, c config, cl cluster) {
	ctx := withTimeout(t, context.Background(), longOpTimeout)
	t.Logf("tearing down cluster %s (set E2E_KEEP_CLUSTER=1 to skip)", cl.fsid)
	c.ssh(ctx, fmt.Sprintf("%scephadm rm-cluster --force --zap-osds --fsid %s", c.sudo(), cl.fsid))
	c.ssh(ctx, fmt.Sprintf("%srm -rf %s", c.sudo(), stateRoot))
}

func breakdownHasKind(breakdown []planKindSummary, kind string) bool {
	for _, entry := range breakdown {
		if entry.Kind == kind {
			return true
		}
	}
	return false
}

// copyTerraformModule copies the *.tf files from src into dst so the repo working tree stays clean.
func copyTerraformModule(t *testing.T, src, dst string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatalf("read terraform module %q: %v", src, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tf") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, entry.Name()))
		if err != nil {
			t.Fatalf("read %q: %v", entry.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(dst, entry.Name()), data, 0o600); err != nil {
			t.Fatalf("write %q: %v", entry.Name(), err)
		}
	}
}
