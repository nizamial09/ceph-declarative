package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/clients"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/plan"
	"github.com/nizamial09/ceph-declarative/internal/resources"
	"github.com/nizamial09/ceph-declarative/internal/resources/rgw"
)

// planFakeClusterClient is a configurable read-only clients.ClusterClient for Plan tests. It
// records every method invocation so a Day-0 plan can be asserted to make zero live calls.
type planFakeClusterClient struct {
	fsid         string
	fsidErr      error
	hostsJSON    string
	servicesJSON string
	calls        int
}

func (c *planFakeClusterClient) Close() {}
func (c *planFakeClusterClient) ClusterFSID() (string, error) {
	c.calls++
	return c.fsid, c.fsidErr
}
func (c *planFakeClusterClient) ApplyOrchestratorSpecs([]byte) (string, error) {
	return "", fmt.Errorf("ApplyOrchestratorSpecs must never be called during plan")
}
func (c *planFakeClusterClient) ListOrchestratorServices(string) ([]byte, error) {
	c.calls++
	if c.servicesJSON == "" {
		return []byte("[]"), nil
	}
	return []byte(c.servicesJSON), nil
}
func (c *planFakeClusterClient) ListOrchestratorDaemons(string) ([]byte, error) {
	c.calls++
	return []byte("[]"), nil
}
func (c *planFakeClusterClient) ListOrchestratorHosts() ([]byte, error) {
	c.calls++
	if c.hostsJSON == "" {
		return []byte("[]"), nil
	}
	return []byte(c.hostsJSON), nil
}
func (c *planFakeClusterClient) ClusterStatusJSON() ([]byte, error)        { return []byte("{}"), nil }
func (c *planFakeClusterClient) SetConfigKey(string, []byte) error         { return nil }
func (c *planFakeClusterClient) GetConfigKey(string) ([]byte, bool, error) { return nil, false, nil }

// stubProvider is a minimal resources.Provider recording the PlanEnv it received.
type stubProvider struct {
	name      string
	order     int
	kinds     []string
	lastEnv   resources.PlanEnv
	planCalls int
}

func (p *stubProvider) Name() string    { return p.name }
func (p *stubProvider) Order() int      { return p.order }
func (p *stubProvider) Kinds() []string { return p.kinds }
func (p *stubProvider) Validate([]manifest.RawResource, *manifest.ParsedManifest) error {
	return nil
}
func (p *stubProvider) Apply(context.Context, resources.Env, []manifest.RawResource) error {
	return nil
}
func (p *stubProvider) Plan(_ context.Context, env resources.PlanEnv, claimed []manifest.RawResource) ([]plan.Item, error) {
	p.lastEnv = env
	p.planCalls++
	items := make([]plan.Item, 0, len(claimed))
	for _, resource := range claimed {
		items = append(items, plan.Item{
			Stage:    plan.StageResources,
			Provider: p.name,
			Kind:     resource.Kind,
			Name:     resource.Kind,
			Action:   plan.ActionCreate,
		})
	}
	return items, nil
}

func rawResource(kind string, docIndex int, yaml string) manifest.RawResource {
	return manifest.RawResource{Kind: kind, DocIndex: docIndex, RawYAML: []byte(yaml)}
}

const testFSID = "588a44b8-db80-4573-820f-b2f4c4d0268a"

func TestPlanDay0ProjectsEverythingAsCreateWithoutClusterCalls(t *testing.T) {
	parsedManifest := &manifest.ParsedManifest{
		TargetFSID:  testFSID,
		ClusterSpec: &manifest.ClusterSpec{Kind: "ClusterSpec"},
		HostSpecs: []manifest.OrchestratorDocument{
			{ServiceType: "host", Hostname: "node1", ServiceName: "host"},
			{ServiceType: "host", Hostname: "node2", ServiceName: "host"},
		},
		ServiceSpecs: []manifest.OrchestratorDocument{
			{ServiceType: "osd", ServiceName: "osd.all"},
		},
		Resources: []manifest.RawResource{
			rawResource("RGWBucket", 1, "kind: RGWBucket\nspec:\n  name: data\n  owner: ops\n"),
		},
	}

	connectCalled := false
	result, err := Plan(context.Background(), PlanOptions{
		ParsedManifest:     parsedManifest,
		TargetFSID:         testFSID,
		Registry:           resources.NewRegistry(rgw.New()),
		DiscoverLocalFSIDs: func() ([]string, error) { return nil, nil },
		Connect: func() (clients.ClusterClient, error) {
			connectCalled = true
			return nil, fmt.Errorf("connect must not be called for a Day-0 plan")
		},
	})
	if err != nil {
		t.Fatalf("Plan error: %v", err)
	}
	if connectCalled {
		t.Fatal("Day-0 plan must not connect to a cluster")
	}
	if result.ClusterExists {
		t.Fatal("Day-0 plan must report ClusterExists=false")
	}

	// 1 ClusterSpec + 2 hosts + 1 service + 1 RGW bucket, all create.
	if result.Summary.Create != 5 || result.Summary.Noop != 0 || result.Summary.Unknown != 0 {
		t.Fatalf("unexpected Day-0 summary: %+v", result.Summary)
	}
	for _, item := range result.Items {
		if item.Action != plan.ActionCreate {
			t.Errorf("Day-0 item %s/%s should be create, got %s", item.Kind, item.Name, item.Action)
		}
	}
	// The bootstrap item must be first and reference the FSID.
	if result.Items[0].Stage != plan.StageBootstrap || result.Items[0].Kind != "ClusterSpec" {
		t.Fatalf("expected first item to be the bootstrap ClusterSpec, got %+v", result.Items[0])
	}
}

func TestPlanDay0WithoutClusterSpecFailsFast(t *testing.T) {
	parsedManifest := &manifest.ParsedManifest{
		TargetFSID:   testFSID,
		ServiceSpecs: []manifest.OrchestratorDocument{{ServiceType: "osd", ServiceName: "osd.all"}},
	}
	_, err := Plan(context.Background(), PlanOptions{
		ParsedManifest:     parsedManifest,
		TargetFSID:         testFSID,
		Registry:           resources.NewRegistry(),
		DiscoverLocalFSIDs: func() ([]string, error) { return nil, nil },
	})
	if !errors.Is(err, ErrNoClusterForDay2) {
		t.Fatalf("expected ErrNoClusterForDay2, got %v", err)
	}
}

func TestPlanExistingClusterClassifiesHostsAndServices(t *testing.T) {
	parsedManifest := &manifest.ParsedManifest{
		TargetFSID:  testFSID,
		ClusterSpec: &manifest.ClusterSpec{Kind: "ClusterSpec"},
		HostSpecs: []manifest.OrchestratorDocument{
			{ServiceType: "host", Hostname: "node1", ServiceName: "host"},
			{ServiceType: "host", Hostname: "node2", ServiceName: "host"},
		},
		ServiceSpecs: []manifest.OrchestratorDocument{
			{ServiceType: "osd", ServiceName: "osd.all"},
			{ServiceType: "mds", ServiceName: "mds.cephfs"},
		},
	}

	fake := &planFakeClusterClient{
		fsid:         testFSID,
		hostsJSON:    `[{"hostname":"node1"}]`,
		servicesJSON: `[{"service_name":"osd.all"}]`,
	}

	result, err := Plan(context.Background(), PlanOptions{
		ParsedManifest:     parsedManifest,
		TargetFSID:         testFSID,
		Registry:           resources.NewRegistry(),
		DiscoverLocalFSIDs: func() ([]string, error) { return []string{testFSID}, nil },
		Connect:            func() (clients.ClusterClient, error) { return fake, nil },
	})
	if err != nil {
		t.Fatalf("Plan error: %v", err)
	}
	if !result.ClusterExists {
		t.Fatal("expected ClusterExists=true")
	}

	actions := map[string]plan.Action{}
	for _, item := range result.Items {
		actions[item.Kind+"/"+item.Name] = item.Action
	}
	want := map[string]plan.Action{
		"ClusterSpec/" + testFSID: plan.ActionNoop,
		"HostSpec/node1":          plan.ActionNoop,
		"HostSpec/node2":          plan.ActionCreate,
		"ServiceSpec/osd.all":     plan.ActionNoop,
		"ServiceSpec/mds.cephfs":  plan.ActionCreate,
	}
	for key, action := range want {
		if actions[key] != action {
			t.Errorf("%s: got %q, want %q", key, actions[key], action)
		}
	}
}

func TestPlanExistingClusterFSIDMismatchFailsFast(t *testing.T) {
	parsedManifest := &manifest.ParsedManifest{
		TargetFSID:  testFSID,
		ClusterSpec: &manifest.ClusterSpec{Kind: "ClusterSpec"},
	}
	fake := &planFakeClusterClient{fsid: "11111111-2222-3333-4444-555555555555"}

	_, err := Plan(context.Background(), PlanOptions{
		ParsedManifest:     parsedManifest,
		TargetFSID:         testFSID,
		Registry:           resources.NewRegistry(),
		DiscoverLocalFSIDs: func() ([]string, error) { return []string{testFSID}, nil },
		Connect:            func() (clients.ClusterClient, error) { return fake, nil },
	})
	if err == nil {
		t.Fatal("expected an FSID mismatch error")
	}
}

// TestPlanSurfacesRegisteredProvidersInOrder proves a second provider registered alongside rgw
// automatically contributes its items, dispatched in deterministic provider Order().
func TestPlanSurfacesRegisteredProvidersInOrder(t *testing.T) {
	early := &stubProvider{name: "aaa-early", order: 50, kinds: []string{"CephFSVolume"}}
	parsedManifest := &manifest.ParsedManifest{
		TargetFSID:  testFSID,
		ClusterSpec: &manifest.ClusterSpec{Kind: "ClusterSpec"},
		Resources: []manifest.RawResource{
			rawResource("RGWBucket", 1, "kind: RGWBucket\nspec:\n  name: data\n  owner: ops\n"),
			rawResource("CephFSVolume", 2, "kind: CephFSVolume\n"),
		},
	}

	// Registered rgw-first to prove the registry sorts by Order(), not registration order.
	result, err := Plan(context.Background(), PlanOptions{
		ParsedManifest:     parsedManifest,
		TargetFSID:         testFSID,
		Registry:           resources.NewRegistry(rgw.New(), early),
		DiscoverLocalFSIDs: func() ([]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("Plan error: %v", err)
	}
	if early.planCalls != 1 {
		t.Fatalf("stub provider Plan should have been called once, got %d", early.planCalls)
	}
	if early.lastEnv.ClusterExists {
		t.Fatal("stub provider should see ClusterExists=false on a Day-0 plan")
	}

	// The early provider (order 50) must appear before rgw (order 100) in the resources stage.
	var earlyIdx, rgwIdx = -1, -1
	for i, item := range result.Items {
		switch item.Kind {
		case "CephFSVolume":
			earlyIdx = i
		case "RGWBucket":
			rgwIdx = i
		}
	}
	if earlyIdx == -1 || rgwIdx == -1 {
		t.Fatalf("expected both provider items, got %+v", result.Items)
	}
	if earlyIdx > rgwIdx {
		t.Fatalf("early provider (order 50) should precede rgw (order 100): early=%d rgw=%d", earlyIdx, rgwIdx)
	}
}
