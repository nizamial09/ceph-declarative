package resources

import (
	"context"
	"fmt"
	"sort"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/plan"
)

// Registry holds the set of registered resource providers and dispatches resources to them
// deterministically.
type Registry struct {
	providers []Provider
}

// NewRegistry builds a registry from the given providers.
func NewRegistry(providers ...Provider) *Registry {
	registry := &Registry{}
	for _, provider := range providers {
		registry.Register(provider)
	}
	return registry
}

// DefaultRegistry returns an empty registry (no providers). Concrete providers live in
// protocol sub-packages (e.g. internal/resources/rgw) that import this boundary, so wiring
// them here would create an import cycle (resources -> rgw -> resources). The application
// therefore assembles its real registry at the command composition root
// (cmd/cephdecl.resourceRegistry); this constructor exists for tests and callers that want a
// registry which rejects every resource kind.
func DefaultRegistry() *Registry {
	return NewRegistry()
}

// Register adds a provider to the registry.
func (r *Registry) Register(provider Provider) {
	r.providers = append(r.providers, provider)
}

// KnownKinds returns every resource kind claimed by a registered provider.
func (r *Registry) KnownKinds() []string {
	var kinds []string
	for _, provider := range r.providers {
		kinds = append(kinds, provider.Kinds()...)
	}
	sort.Strings(kinds)
	return kinds
}

// Validate rejects unknown kinds first (referencing the exact document), then groups
// resources by provider in Order() sequence and invokes each matching provider's Validate.
// It is called during foreground pre-flight so a bad manifest fails fast before detaching.
func (r *Registry) Validate(resources []manifest.RawResource, parsedManifest *manifest.ParsedManifest) error {
	for _, resource := range resources {
		if _, found := r.providerForKind(resource.Kind); !found {
			return fmt.Errorf("document %d declares resource kind %q, which no registered resource provider recognizes", resource.DocIndex, resource.Kind)
		}
	}

	for _, provider := range r.providersInOrder() {
		claimed := resourcesForProvider(provider, resources)
		if len(claimed) == 0 {
			continue
		}
		if err := provider.Validate(claimed, parsedManifest); err != nil {
			return fmt.Errorf("resource provider %q rejected its resources: %w", provider.Name(), err)
		}
	}
	return nil
}

// Apply dispatches each provider's claimed resources in Order() sequence against the ready
// cluster. Providers with no claimed resources are skipped.
func (r *Registry) Apply(ctx context.Context, env Env, resources []manifest.RawResource) error {
	for _, provider := range r.providersInOrder() {
		claimed := resourcesForProvider(provider, resources)
		if len(claimed) == 0 {
			continue
		}
		if err := provider.Apply(ctx, env, claimed); err != nil {
			return fmt.Errorf("resource provider %q failed to apply: %w", provider.Name(), err)
		}
	}
	return nil
}

// Plan dispatches each provider's claimed resources to its read-only Plan in Order() sequence,
// concatenating the returned items so the overall plan lists resources in deterministic provider
// order. Providers with no claimed resources are skipped. It mutates nothing.
func (r *Registry) Plan(ctx context.Context, env PlanEnv, resources []manifest.RawResource) ([]plan.Item, error) {
	var items []plan.Item
	for _, provider := range r.providersInOrder() {
		claimed := resourcesForProvider(provider, resources)
		if len(claimed) == 0 {
			continue
		}
		providerItems, err := provider.Plan(ctx, env, claimed)
		if err != nil {
			return nil, fmt.Errorf("resource provider %q failed to plan: %w", provider.Name(), err)
		}
		items = append(items, providerItems...)
	}
	return items, nil
}

// providersInOrder returns registered providers sorted deterministically by Order() then
// Name(), so dispatch is stable regardless of registration order.
func (r *Registry) providersInOrder() []Provider {
	ordered := make([]Provider, len(r.providers))
	copy(ordered, r.providers)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Order() != ordered[j].Order() {
			return ordered[i].Order() < ordered[j].Order()
		}
		return ordered[i].Name() < ordered[j].Name()
	})
	return ordered
}

// providerForKind returns the first provider (in Order()) that claims the given kind.
func (r *Registry) providerForKind(kind string) (Provider, bool) {
	for _, provider := range r.providersInOrder() {
		for _, claimedKind := range provider.Kinds() {
			if claimedKind == kind {
				return provider, true
			}
		}
	}
	return nil, false
}

// resourcesForProvider returns the subset of resources whose kind the provider claims,
// preserving their original order.
func resourcesForProvider(provider Provider, resources []manifest.RawResource) []manifest.RawResource {
	claimedKinds := make(map[string]bool)
	for _, kind := range provider.Kinds() {
		claimedKinds[kind] = true
	}
	var claimed []manifest.RawResource
	for _, resource := range resources {
		if claimedKinds[resource.Kind] {
			claimed = append(claimed, resource)
		}
	}
	return claimed
}
