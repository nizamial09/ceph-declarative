package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/nizamial09/ceph-declarative/internal/bootstrap"
	"github.com/nizamial09/ceph-declarative/internal/cephstate"
	"github.com/nizamial09/ceph-declarative/internal/clients"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/orchestrator"
	"github.com/nizamial09/ceph-declarative/internal/preconditions"
	"github.com/nizamial09/ceph-declarative/internal/resources"
	"github.com/nizamial09/ceph-declarative/internal/runstate"
)

// baseStages is the ordered set of stages present in every run. The optional "resources"
// stage is appended only when the manifest declares logical resources (see pipelineStages).
var baseStages = []string{"manifest", "bootstrap", "connect", "apply", "readiness"}

// resourcesStage is the name of the optional post-readiness logical-resource provisioning
// stage. It is deliberately distinct from OSD/storage-daemon deployment (handled in "apply").
const resourcesStage = "resources"

// Skipped-stage summaries, kept as constants so the pre-marked (NewState) and runtime
// (SkipStage) paths record identical, non-blank text.
const skipSummaryNoSpecs = "no additional hosts or service specs declared"

// skipSummaryNoClusterSpec marks the bootstrap stage skipped on a Day-2 apply (no ClusterSpec):
// the target cluster already exists and is verified live in the connect stage.
const skipSummaryNoClusterSpec = "no ClusterSpec in manifest; targeting existing cluster"

// pipelineStages returns the ordered stage names for a manifest: the base five, plus the
// "resources" stage only when logical resources are declared (so plain cluster/host/daemon
// deployments end cleanly at readiness with five stages).
func pipelineStages(parsedManifest *manifest.ParsedManifest) []string {
	stages := append([]string{}, baseStages...)
	if manifestHasResources(parsedManifest) {
		stages = append(stages, resourcesStage)
	}
	return stages
}

// runPipeline executes the full apply pipeline, reporting through the given recorder.
// The recorder is passed to internal packages purely as a ui.Reporter, so they stay
// decoupled from runstate; the command layer uses its control methods (SkipStage).
func runPipeline(ctx context.Context, recorder *runstate.Recorder, cfg applyConfig) error {
	// Stage 1: Parse and validate the manifest.
	manifestStage := recorder.Stage("manifest", "loading "+strings.Join(cfg.manifestPaths, ", "))
	parsedManifest, err := manifest.LoadManifests(cfg.manifestPaths)
	if err != nil {
		manifestStage.Fail(err)
		return fmt.Errorf("manifest load failed: %w", err)
	}
	// cfg.fsid is the FSID resolved in pre-flight (manifest, --fsid, or local discovery); it is the
	// authoritative target the rest of the pipeline verifies and keys against.
	targetFSID := cfg.fsid
	manifestStage.Done("parsed manifest",
		slog.String("fsid", targetFSID),
		slog.Int("hosts", len(parsedManifest.HostSpecs)),
		slog.Int("services", len(parsedManifest.ServiceSpecs)),
	)

	// Stage 2: Idempotent cluster bootstrap. Skipped on a Day-2 apply (no ClusterSpec): the target
	// cluster already exists and its identity is verified live in the connect stage below.
	commandRunner := clients.NewHostCommandRunner()
	if parsedManifest.ClusterSpec == nil {
		recorder.SkipStage("bootstrap", skipSummaryNoClusterSpec)
	} else {
		bootstrapStage := recorder.Stage("bootstrap", "checking cluster bootstrap state")
		bootstrapper := bootstrap.NewBootstrapper(commandRunner, recorder)
		bootstrapResult, err := bootstrapper.EnsureClusterBootstrapped(ctx, parsedManifest)
		if err != nil {
			bootstrapStage.Fail(err)
			return err
		}
		if bootstrapResult.AlreadyBootstrapped {
			bootstrapStage.Done("cluster already bootstrapped", slog.String("fsid", bootstrapResult.FSID))
		} else {
			bootstrapStage.Done("bootstrapped cluster", slog.String("fsid", bootstrapResult.FSID))
		}
	}

	// Stage 3: Cluster connection + live FSID verification against the resolved target FSID.
	connectStage := recorder.Stage("connect", "connecting to cluster and verifying FSID")
	clusterClient, err := clients.NewRADOSClusterClient(cfg.configPath, cfg.keyringPath, "admin")
	if err != nil {
		connectStage.Fail(err)
		return fmt.Errorf("rados connection failed: %w", err)
	}
	defer clusterClient.Close()

	liveFSID, err := bootstrap.VerifyLiveClusterFSID(clusterClient, targetFSID)
	if err != nil {
		connectStage.Fail(err)
		return err
	}
	connectStage.Done("verified live cluster FSID", slog.String("fsid", liveFSID))

	// Stage 4: Apply HostSpecs (batched) and ServiceSpecs. Skipped when there is
	// nothing to apply, so stage numbering never goes stale.
	hostCount := len(parsedManifest.HostSpecs)
	serviceCount := len(parsedManifest.ServiceSpecs)
	if hostCount > 0 || serviceCount > 0 {
		applyStage := recorder.Stage("apply", "adding hosts and applying service specs")
		if err := orchestrator.ApplyHostAndServiceSpecs(ctx, clusterClient, parsedManifest, orchestrator.ApplyOptions{
			HostBatchSize: cfg.hostBatchSize,
			Reporter:      recorder,
		}); err != nil {
			applyStage.Fail(err)
			return err
		}
		applyStage.Done(applyStageSummary(hostCount, serviceCount),
			slog.Int("hosts", hostCount),
			slog.Int("services", serviceCount),
		)
	} else {
		recorder.SkipStage("apply", skipSummaryNoSpecs)
	}

	// Stage 5: Wait for the cluster to converge — expected hosts online, managed services
	// at their host-capped targets, declared services deployed, and OSDs up+in when expected.
	requiredOSDs := resolveMinimumOSDs(cfg.minOSDs, parsedManifest)
	readinessStage := recorder.Stage("readiness", "waiting for hosts, services, and OSDs to converge")
	readinessSummary, err := preconditions.WaitForInfrastructureReadiness(ctx, clusterClient, preconditions.ReadinessOptions{
		ExpectedHosts: parsedManifest.ExpectedHosts(),
		ServiceSpecs:  parsedManifest.ServiceSpecs,
		MinOSDs:       requiredOSDs,
		Timeout:       cfg.timeout,
		Reporter:      recorder,
	})
	if err != nil {
		readinessStage.Fail(err)
		return err
	}
	readinessStage.Done(readinessSummary)

	// Stage 6 (optional): Provision declarative logical resources on the ready cluster via
	// the generic provider registry. The stage exists only when the manifest declares
	// resources — plain cluster/host/daemon deployments end at readiness. It stays
	// protocol-agnostic, so core packages never branch per service.
	if manifestHasResources(parsedManifest) {
		resourcesStageHandle := recorder.Stage(resourcesStage, "provisioning declared resources")
		registry := resourceRegistry()
		if err := registry.Validate(parsedManifest.Resources, parsedManifest); err != nil {
			resourcesStageHandle.Fail(err)
			return err
		}
		env := resources.Env{
			ClusterClient: clusterClient,
			Runner:        commandRunner,
			Reporter:      recorder,
		}
		if err := registry.Apply(ctx, env, parsedManifest.Resources); err != nil {
			resourcesStageHandle.Fail(err)
			return err
		}
		resourcesStageHandle.Done("resources provisioned",
			slog.Int("resources", len(parsedManifest.Resources)),
		)
	}
	return nil
}

// applyStageSummary renders the apply-stage summary accurately for what was applied. The
// caller only reaches this with at least one host or service.
func applyStageSummary(hosts, services int) string {
	switch {
	case hosts > 0 && services > 0:
		return fmt.Sprintf("%d %s and %d service %s applied",
			hosts, cephstate.Plural("host", hosts), services, cephstate.Plural("spec", services))
	case hosts > 0:
		return fmt.Sprintf("%d %s applied", hosts, cephstate.Plural("host", hosts))
	default:
		return fmt.Sprintf("%d service %s applied", services, cephstate.Plural("spec", services))
	}
}

func resolveMinimumOSDs(flagValue int, parsedManifest *manifest.ParsedManifest) int {
	if flagValue >= 0 {
		return flagValue
	}
	if len(parsedManifest.ServicesByType("osd")) > 0 {
		return 1
	}
	return 0
}

// manifestSkipsApply reports whether the manifest has no orchestrator specs, so the
// apply stage can be pre-marked skipped in the initial state.
func manifestSkipsApply(parsedManifest *manifest.ParsedManifest) bool {
	return len(parsedManifest.HostSpecs) == 0 && len(parsedManifest.ServiceSpecs) == 0
}

// manifestHasResources reports whether the manifest declares any logical resources, which
// determines whether the optional "resources" stage is present at all.
func manifestHasResources(parsedManifest *manifest.ParsedManifest) bool {
	return len(parsedManifest.Resources) > 0
}

// skippedStageSummaries maps each stage that has no work for this manifest to the concise
// summary shown in status, so the SUMMARY column is never blank. Stages that are omitted
// entirely (e.g. "resources" when none are declared) are not listed here.
func skippedStageSummaries(parsedManifest *manifest.ParsedManifest) map[string]string {
	skipped := map[string]string{}
	if parsedManifest.ClusterSpec == nil {
		skipped["bootstrap"] = skipSummaryNoClusterSpec
	}
	if manifestSkipsApply(parsedManifest) {
		skipped["apply"] = skipSummaryNoSpecs
	}
	return skipped
}
