package rgw

import (
	"context"
	"fmt"
	"log/slog"
	"sort"

	"github.com/ceph/go-ceph/rgw/admin"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/resources"
)

// Kind is the single manifest resource kind this provider claims.
const Kind = "RGWUser"

// providerOrder places RGW provisioning deterministically among providers. It is spaced so
// future protocol providers (CephFS, RBD, ...) can be ordered before or after without renumber.
const providerOrder = 100

// adminClientFactory builds an Admin Ops API client for a resolved endpoint and credentials.
// It is a field on Provider so tests can inject a fake without a live RGW.
type adminClientFactory func(endpoint string, creds adminCredentials, httpClient admin.HTTPClient) (rgwAdminClient, error)

// Provider is the internal/resources.Provider for RADOS Gateway resources.
type Provider struct {
	// newAdminClient builds the Admin Ops API client; defaults to the real go-ceph client.
	newAdminClient adminClientFactory
}

// New returns an RGW provider wired with the real Admin Ops API client factory.
func New() *Provider {
	return &Provider{newAdminClient: defaultAdminClientFactory}
}

// Name implements resources.Provider.
func (p *Provider) Name() string { return "rgw" }

// Order implements resources.Provider.
func (p *Provider) Order() int { return providerOrder }

// Kinds implements resources.Provider.
func (p *Provider) Kinds() []string { return []string{Kind} }

// Validate parses and checks every claimed RGWUser document during pre-flight: strict schema,
// required fields, bounds, cap formatting, and cross-document uid uniqueness.
func (p *Provider) Validate(claimed []manifest.RawResource, _ *manifest.ParsedManifest) error {
	seenUID := make(map[string]int, len(claimed))
	for _, resource := range claimed {
		spec, err := parseRGWUser(resource)
		if err != nil {
			return err
		}
		if err := spec.validate(); err != nil {
			return err
		}
		if firstDoc, exists := seenUID[spec.UID]; exists {
			return fmt.Errorf("document %d: duplicate RGWUser spec.uid %q (first declared in document %d); uids must be unique within a manifest", spec.docIndex, spec.UID, firstDoc)
		}
		seenUID[spec.UID] = spec.docIndex
	}
	return nil
}

// Apply bootstraps the cephdecl-admin credential, then reconciles every declared RGWUser,
// grouped by target RGW service so a single Admin Ops client is reused per endpoint. It emits
// a concise stage summary and never logs or persists any key material.
func (p *Provider) Apply(ctx context.Context, env resources.Env, claimed []manifest.RawResource) error {
	commander, ok := env.ClusterClient.(clusterCommander)
	if !ok {
		return fmt.Errorf("rgw provider requires a cluster client supporting raw mgr/mon commands")
	}

	specs := make([]rgwUserSpec, 0, len(claimed))
	for _, resource := range claimed {
		spec, err := parseRGWUser(resource)
		if err != nil {
			return err
		}
		specs = append(specs, spec)
	}

	creds, err := bootstrapAdminCredentials(ctx, commander, env.Runner)
	if err != nil {
		return err
	}

	var created, updated, unchanged int
	for _, group := range groupByService(specs) {
		endpoint, err := discoverRGWEndpoint(commander, group.serviceID)
		if err != nil {
			return err
		}
		client, err := p.newAdminClient(endpoint.url, creds, endpoint.httpClient)
		if err != nil {
			return err
		}
		for _, spec := range group.specs {
			outcome, err := reconcileUser(ctx, client, spec)
			if err != nil {
				return err
			}
			switch outcome {
			case outcomeCreated:
				created++
				env.Reporter.Event("created RGW user", slog.String("uid", spec.UID))
			case outcomeUpdated:
				updated++
				env.Reporter.Event("updated RGW user", slog.String("uid", spec.UID))
			case outcomeUnchanged:
				unchanged++
			}
		}
	}

	env.Reporter.Event(reconcileSummary(len(specs), created, updated, unchanged))
	return nil
}

// serviceGroup is a set of user specs targeting one RGW service (serviceID "" = default/first).
type serviceGroup struct {
	serviceID string
	specs     []rgwUserSpec
}

// groupByService buckets specs by target service_id, preserving first-seen spec order within a
// group and deterministic group order (by serviceID) so endpoint discovery and dispatch are stable.
func groupByService(specs []rgwUserSpec) []serviceGroup {
	indexByID := make(map[string]int)
	var groups []serviceGroup
	for _, spec := range specs {
		idx, ok := indexByID[spec.ServiceID]
		if !ok {
			indexByID[spec.ServiceID] = len(groups)
			groups = append(groups, serviceGroup{serviceID: spec.ServiceID})
			idx = len(groups) - 1
		}
		groups[idx].specs = append(groups[idx].specs, spec)
	}
	sort.SliceStable(groups, func(i, j int) bool {
		return groups[i].serviceID < groups[j].serviceID
	})
	return groups
}

// reconcileSummary renders the human-readable stage summary, e.g.
// "2 RGW users reconciled (1 created, 1 unchanged)".
func reconcileSummary(total, created, updated, unchanged int) string {
	noun := "users"
	if total == 1 {
		noun = "user"
	}
	return fmt.Sprintf("%d RGW %s reconciled (%d created, %d updated, %d unchanged)",
		total, noun, created, updated, unchanged)
}
