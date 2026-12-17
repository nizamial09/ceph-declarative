package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/nizamial09/ceph-declarative/internal/bootstrap"
	"github.com/nizamial09/ceph-declarative/internal/clients"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/plan"
	"github.com/nizamial09/ceph-declarative/internal/resources"
)

// ClusterSpecKind / HostSpecKind / ServiceSpecKind are the plan item kinds for the three core
// (protocol-agnostic) document types the pipeline deploys.
const (
	clusterSpecKind = "ClusterSpec"
	hostSpecKind    = "HostSpec"
	serviceSpecKind = "ServiceSpec"
)

// ErrNoClusterForDay2 is returned when no local cluster exists and the manifest declares no
// ClusterSpec to bootstrap one, so there is nothing a Day-2 plan could target.
var ErrNoClusterForDay2 = errors.New("no local Ceph cluster found and the manifest declares no ClusterSpec; " +
	"supply a manifest with a ClusterSpec to preview a Day-0 bootstrap, or run plan on a host that belongs to the target cluster")

// PlanOptions carries everything orchestrator.Plan needs. The manifest, FSID, and registry are
// resolved/validated by the caller (reusing the exact apply pre-flight path), so Plan performs no
// duplicate validation. The two function seams keep Plan read-only, side-effect-free, and offline
// in tests: it never spawns a worker, takes a lock, writes run state, or runs cephadm.
type PlanOptions struct {
	ParsedManifest *manifest.ParsedManifest
	TargetFSID     string
	Registry       *resources.Registry

	// DiscoverLocalFSIDs returns the FSIDs of clusters with a monitor on this host. It is the
	// read-only, CGO-free gate that decides a Day-0 (no cluster) versus Day-2 (existing cluster)
	// plan without issuing a single live-cluster call. Required.
	DiscoverLocalFSIDs func() ([]string, error)
	// Connect opens a read-only cluster client. It is invoked only when a local cluster exists,
	// so a Day-0 plan makes zero live-cluster calls. Required for the existing-cluster path.
	Connect func() (clients.ClusterClient, error)
}

// Plan produces a read-only preview of what `cephdecl apply` would do, with zero side effects: no
// worker, no flock, no state.json/events.jsonl, no cephadm, and no cluster mutation. It classifies
// the core ClusterSpec/HostSpec/ServiceSpec documents and then dispatches logical resources to the
// provider registry in deterministic order.
func Plan(ctx context.Context, opts PlanOptions) (*plan.Result, error) {
	if opts.ParsedManifest == nil {
		return nil, fmt.Errorf("plan requires a parsed manifest")
	}
	if opts.Registry == nil {
		return nil, fmt.Errorf("plan requires a resource registry")
	}
	if opts.DiscoverLocalFSIDs == nil {
		return nil, fmt.Errorf("plan requires a local-cluster discovery function")
	}

	localFSIDs, err := opts.DiscoverLocalFSIDs()
	if err != nil {
		return nil, fmt.Errorf("failed to discover local clusters: %w", err)
	}

	if len(localFSIDs) == 0 {
		return planWithoutCluster(ctx, opts)
	}
	return planWithCluster(ctx, opts)
}

// planWithoutCluster builds a Day-0 preview: the ClusterSpec is created, every host/service/resource
// is projected as a create against the not-yet-bootstrapped cluster, and no cluster call is made.
func planWithoutCluster(ctx context.Context, opts PlanOptions) (*plan.Result, error) {
	parsedManifest := opts.ParsedManifest
	if parsedManifest.ClusterSpec == nil {
		return nil, ErrNoClusterForDay2
	}

	items := []plan.Item{{
		Stage:  plan.StageBootstrap,
		Kind:   clusterSpecKind,
		Name:   opts.TargetFSID,
		Action: plan.ActionCreate,
		Reason: "no existing cluster found",
	}}

	for _, host := range parsedManifest.HostSpecs {
		items = append(items, hostItem(host, plan.ActionCreate, "cluster not yet bootstrapped"))
	}
	for _, service := range parsedManifest.ServiceSpecs {
		items = append(items, serviceItem(service, plan.ActionCreate, "cluster not yet bootstrapped"))
	}

	providerItems, err := opts.Registry.Plan(ctx, resources.PlanEnv{
		ClusterExists:    false,
		TargetFSID:       opts.TargetFSID,
		CephClient:       nil,
		DeclaredServices: parsedManifest.ServiceSpecs,
	}, parsedManifest.Resources)
	if err != nil {
		return nil, err
	}
	items = append(items, providerItems...)

	return plan.NewResult(opts.TargetFSID, false, items), nil
}

// planWithCluster builds a Day-2 preview against the existing cluster: it connects read-only,
// verifies the live FSID against the target (failing fast on mismatch), and classifies each
// declared host/service/resource against live state.
func planWithCluster(ctx context.Context, opts PlanOptions) (*plan.Result, error) {
	parsedManifest := opts.ParsedManifest
	if opts.Connect == nil {
		return nil, fmt.Errorf("plan requires a cluster connector for an existing cluster")
	}

	clusterClient, err := opts.Connect()
	if err != nil {
		return nil, fmt.Errorf("failed to connect to the existing cluster: %w", err)
	}
	defer clusterClient.Close()

	liveFSID, err := bootstrap.VerifyLiveClusterFSID(clusterClient, opts.TargetFSID)
	if err != nil {
		return nil, err
	}

	var items []plan.Item
	if parsedManifest.ClusterSpec != nil {
		items = append(items, plan.Item{
			Stage:  plan.StageBootstrap,
			Kind:   clusterSpecKind,
			Name:   liveFSID,
			Action: plan.ActionNoop,
			Reason: "cluster already exists; bootstrap will be skipped",
		})
	}

	liveHosts, err := listLiveHosts(clusterClient)
	if err != nil {
		return nil, err
	}
	for _, host := range parsedManifest.HostSpecs {
		if liveHosts[host.Hostname] {
			items = append(items, hostItem(host, plan.ActionNoop, "already a cluster member"))
		} else {
			items = append(items, hostItem(host, plan.ActionCreate, "not found"))
		}
	}

	liveServices, err := listLiveServices(clusterClient)
	if err != nil {
		return nil, err
	}
	for _, service := range parsedManifest.ServiceSpecs {
		if liveServices[service.ServiceName] {
			items = append(items, serviceItem(service, plan.ActionNoop, "already exists"))
		} else {
			items = append(items, serviceItem(service, plan.ActionCreate, "not found"))
		}
	}

	providerItems, err := opts.Registry.Plan(ctx, resources.PlanEnv{
		ClusterExists:    true,
		TargetFSID:       liveFSID,
		CephClient:       clusterClient,
		DeclaredServices: parsedManifest.ServiceSpecs,
	}, parsedManifest.Resources)
	if err != nil {
		return nil, err
	}
	items = append(items, providerItems...)

	return plan.NewResult(opts.TargetFSID, true, items), nil
}

func hostItem(doc manifest.OrchestratorDocument, action plan.Action, reason string) plan.Item {
	name := doc.Hostname
	if name == "" {
		name = doc.ServiceName
	}
	return plan.Item{
		Stage:      plan.StageHosts,
		Kind:       hostSpecKind,
		Name:       name,
		Action:     action,
		Reason:     reason,
		SourceFile: doc.SourceFile,
	}
}

func serviceItem(doc manifest.OrchestratorDocument, action plan.Action, reason string) plan.Item {
	return plan.Item{
		Stage:      plan.StageServices,
		Kind:       serviceSpecKind,
		Name:       doc.ServiceName,
		Action:     action,
		Reason:     reason,
		SourceFile: doc.SourceFile,
	}
}

// listLiveHosts reads the cluster's hosts read-only (`orch host ls`) into a membership set.
func listLiveHosts(clusterClient clients.ClusterClient) (map[string]bool, error) {
	raw, err := clusterClient.ListOrchestratorHosts()
	if err != nil {
		return nil, fmt.Errorf("failed to list cluster hosts: %w", err)
	}
	var hosts []struct {
		Hostname string `json:"hostname"`
	}
	if err := json.Unmarshal(raw, &hosts); err != nil {
		return nil, fmt.Errorf("failed to parse cluster host list: %w", err)
	}
	set := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		set[host.Hostname] = true
	}
	return set, nil
}

// listLiveServices reads the cluster's services read-only (`orch ls`) into a membership set keyed
// by service_name.
func listLiveServices(clusterClient clients.ClusterClient) (map[string]bool, error) {
	raw, err := clusterClient.ListOrchestratorServices("")
	if err != nil {
		return nil, fmt.Errorf("failed to list cluster services: %w", err)
	}
	var services []struct {
		ServiceName string `json:"service_name"`
	}
	if err := json.Unmarshal(raw, &services); err != nil {
		return nil, fmt.Errorf("failed to parse cluster service list: %w", err)
	}
	set := make(map[string]bool, len(services))
	for _, service := range services {
		set[service.ServiceName] = true
	}
	return set, nil
}
