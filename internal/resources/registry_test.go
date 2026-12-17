package resources

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/plan"
)

// mockProvider is a configurable Provider used to exercise registry ordering and dispatch
// without touching a real cluster.
type mockProvider struct {
	name         string
	order        int
	kinds        []string
	validateErr  error
	applyErr     error
	planErr      error
	validateSeen [][]manifest.RawResource
	applySeen    [][]manifest.RawResource
	planSeen     [][]manifest.RawResource
	planEnvSeen  []PlanEnv
}

func (m *mockProvider) Name() string    { return m.name }
func (m *mockProvider) Order() int      { return m.order }
func (m *mockProvider) Kinds() []string { return m.kinds }

func (m *mockProvider) Validate(resources []manifest.RawResource, _ *manifest.ParsedManifest) error {
	m.validateSeen = append(m.validateSeen, resources)
	return m.validateErr
}

func (m *mockProvider) Apply(_ context.Context, _ Env, resources []manifest.RawResource) error {
	m.applySeen = append(m.applySeen, resources)
	return m.applyErr
}

func (m *mockProvider) Plan(_ context.Context, env PlanEnv, resources []manifest.RawResource) ([]plan.Item, error) {
	m.planSeen = append(m.planSeen, resources)
	m.planEnvSeen = append(m.planEnvSeen, env)
	if m.planErr != nil {
		return nil, m.planErr
	}
	items := make([]plan.Item, 0, len(resources))
	for _, resource := range resources {
		items = append(items, plan.Item{
			Stage:    plan.StageResources,
			Provider: m.name,
			Kind:     resource.Kind,
			Name:     resource.Kind,
			Action:   plan.ActionCreate,
			DocIndex: resource.DocIndex,
		})
	}
	return items, nil
}

func resource(kind string, docIndex int) manifest.RawResource {
	return manifest.RawResource{Kind: kind, DocIndex: docIndex}
}

func TestValidateRejectsUnknownKind(t *testing.T) {
	registry := NewRegistry(&mockProvider{name: "rgw", kinds: []string{"RGWUser"}})

	err := registry.Validate([]manifest.RawResource{resource("CephFSVolume", 7)}, nil)
	if err == nil {
		t.Fatal("expected unknown-kind rejection, got nil")
	}
	// The error must reference the exact document and the offending kind.
	for _, want := range []string{"document 7", "CephFSVolume"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err.Error(), want)
		}
	}
}

func TestValidateDispatchesToClaimingProviderOnly(t *testing.T) {
	rgw := &mockProvider{name: "rgw", order: 10, kinds: []string{"RGWUser", "RGWBucket"}}
	cephfs := &mockProvider{name: "cephfs", order: 20, kinds: []string{"CephFSVolume"}}
	registry := NewRegistry(rgw, cephfs)

	resources := []manifest.RawResource{
		resource("RGWUser", 1),
		resource("CephFSVolume", 2),
		resource("RGWBucket", 3),
	}
	if err := registry.Validate(resources, nil); err != nil {
		t.Fatalf("unexpected validate error: %v", err)
	}

	if len(rgw.validateSeen) != 1 || len(rgw.validateSeen[0]) != 2 {
		t.Fatalf("rgw should have validated 2 resources, got %+v", rgw.validateSeen)
	}
	if len(cephfs.validateSeen) != 1 || len(cephfs.validateSeen[0]) != 1 {
		t.Fatalf("cephfs should have validated 1 resource, got %+v", cephfs.validateSeen)
	}
	// Claimed order is preserved within a provider.
	if rgw.validateSeen[0][0].Kind != "RGWUser" || rgw.validateSeen[0][1].Kind != "RGWBucket" {
		t.Fatalf("rgw claimed resources out of order: %+v", rgw.validateSeen[0])
	}
}

func TestValidatePropagatesProviderError(t *testing.T) {
	boom := errors.New("bucket owner missing")
	registry := NewRegistry(&mockProvider{name: "rgw", kinds: []string{"RGWBucket"}, validateErr: boom})

	err := registry.Validate([]manifest.RawResource{resource("RGWBucket", 4)}, nil)
	if !errors.Is(err, boom) {
		t.Fatalf("expected wrapped provider error, got %v", err)
	}
	if !strings.Contains(err.Error(), "rgw") {
		t.Fatalf("error should name the provider: %v", err)
	}
}

func TestApplyDispatchesInDeterministicOrder(t *testing.T) {
	var sequence []string
	// Registered out of Order() sequence to prove the registry sorts, not insertion order.
	second := &orderRecordingProvider{mockProvider: mockProvider{name: "second", order: 20, kinds: []string{"B"}}, seq: &sequence}
	first := &orderRecordingProvider{mockProvider: mockProvider{name: "first", order: 10, kinds: []string{"A"}}, seq: &sequence}
	registry := NewRegistry(second, first)

	err := registry.Apply(context.Background(), Env{}, []manifest.RawResource{resource("B", 1), resource("A", 2)})
	if err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	if len(sequence) != 2 || sequence[0] != "first" || sequence[1] != "second" {
		t.Fatalf("expected order [first second], got %v", sequence)
	}
}

func TestApplyTiesBrokenByName(t *testing.T) {
	var sequence []string
	bravo := &orderRecordingProvider{mockProvider: mockProvider{name: "bravo", order: 5, kinds: []string{"B"}}, seq: &sequence}
	alpha := &orderRecordingProvider{mockProvider: mockProvider{name: "alpha", order: 5, kinds: []string{"A"}}, seq: &sequence}
	registry := NewRegistry(bravo, alpha)

	if err := registry.Apply(context.Background(), Env{}, []manifest.RawResource{resource("B", 1), resource("A", 2)}); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	if len(sequence) != 2 || sequence[0] != "alpha" || sequence[1] != "bravo" {
		t.Fatalf("expected name-ordered [alpha bravo], got %v", sequence)
	}
}

func TestApplySkipsProvidersWithNoResources(t *testing.T) {
	rgw := &mockProvider{name: "rgw", kinds: []string{"RGWUser"}}
	cephfs := &mockProvider{name: "cephfs", kinds: []string{"CephFSVolume"}}
	registry := NewRegistry(rgw, cephfs)

	if err := registry.Apply(context.Background(), Env{}, []manifest.RawResource{resource("RGWUser", 1)}); err != nil {
		t.Fatalf("unexpected apply error: %v", err)
	}
	if len(rgw.applySeen) != 1 {
		t.Fatalf("rgw should have applied once, got %d", len(rgw.applySeen))
	}
	if len(cephfs.applySeen) != 0 {
		t.Fatalf("cephfs should not have been invoked, got %d", len(cephfs.applySeen))
	}
}

func TestDefaultRegistryRejectsAllResources(t *testing.T) {
	// No provider is wired yet: every declared resource kind must be rejected.
	err := DefaultRegistry().Validate([]manifest.RawResource{resource("RGWUser", 1)}, nil)
	if err == nil {
		t.Fatal("expected default (empty) registry to reject all resource kinds")
	}
}

func TestKnownKindsSorted(t *testing.T) {
	registry := NewRegistry(
		&mockProvider{name: "rgw", kinds: []string{"RGWUser", "RGWBucket"}},
		&mockProvider{name: "cephfs", kinds: []string{"CephFSVolume"}},
	)
	got := registry.KnownKinds()
	want := []string{"CephFSVolume", "RGWBucket", "RGWUser"}
	if len(got) != len(want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected %v, got %v", want, got)
		}
	}
}

func TestPlanDispatchesInOrderAndPassesEnv(t *testing.T) {
	second := &mockProvider{name: "second", order: 20, kinds: []string{"B"}}
	first := &mockProvider{name: "first", order: 10, kinds: []string{"A"}}
	registry := NewRegistry(second, first)

	env := PlanEnv{ClusterExists: true, TargetFSID: "fsid-9"}
	items, err := registry.Plan(context.Background(), env, []manifest.RawResource{resource("B", 1), resource("A", 2)})
	if err != nil {
		t.Fatalf("unexpected plan error: %v", err)
	}
	// Items are concatenated in provider Order(): first (10) then second (20).
	if len(items) != 2 || items[0].Provider != "first" || items[1].Provider != "second" {
		t.Fatalf("items out of provider order: %+v", items)
	}
	// Every provider with claimed resources receives the same read-only env.
	for _, provider := range []*mockProvider{first, second} {
		if len(provider.planEnvSeen) != 1 || !provider.planEnvSeen[0].ClusterExists || provider.planEnvSeen[0].TargetFSID != "fsid-9" {
			t.Fatalf("provider %q saw wrong env: %+v", provider.name, provider.planEnvSeen)
		}
	}
}

func TestPlanPropagatesProviderError(t *testing.T) {
	boom := errors.New("cannot inspect")
	registry := NewRegistry(&mockProvider{name: "rgw", kinds: []string{"RGWUser"}, planErr: boom})

	_, err := registry.Plan(context.Background(), PlanEnv{}, []manifest.RawResource{resource("RGWUser", 1)})
	if !errors.Is(err, boom) {
		t.Fatalf("expected wrapped provider error, got %v", err)
	}
	if !strings.Contains(err.Error(), "rgw") {
		t.Fatalf("error should name the provider: %v", err)
	}
}

// orderRecordingProvider records the order in which Apply is invoked across providers.
type orderRecordingProvider struct {
	mockProvider
	seq *[]string
}

func (p *orderRecordingProvider) Apply(_ context.Context, _ Env, _ []manifest.RawResource) error {
	*p.seq = append(*p.seq, p.name)
	return nil
}
