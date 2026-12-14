// Package resources is the provider boundary for post-readiness, protocol-specific logical
// resource provisioning (RGW users/buckets, CephFS volumes, RBD images, SMB shares,
// NVMe-oF, ...). It is deliberately distinct from OSD/storage-daemon deployment, which the
// core pipeline handles as native cephadm specs. Core packages (manifest, bootstrap,
// orchestrator, preconditions, runstate) stay protocol-agnostic: they only ever see generic
// manifest.RawResource documents. Each protocol lives in its own sub-package implementing
// Provider and is wired into the registry here, so adding one never requires a per-service
// branch in a core package.
package resources

import (
	"context"

	"github.com/nizamial09/ceph-declarative/internal/clients"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/ui"
)

// Env carries the shared dependencies a provider needs to provision resources against a
// live, ready cluster. Everything is behind an interface (ClusterClient, CommandRunner,
// Reporter) so provider tests stay cluster-free and the output boundary is preserved —
// providers report through the Reporter and never write to the terminal directly.
type Env struct {
	ClusterClient clients.ClusterClient
	Runner        clients.CommandRunner
	Reporter      ui.Reporter
}

// Provider provisions one or more declarative resource kinds after the cluster is ready.
//
//   - Name is a stable, human-readable identifier used in logs and errors.
//   - Order controls deterministic dispatch sequence across providers (lower runs first;
//     ties broken by Name).
//   - Kinds lists the manifest resource kinds this provider claims.
//   - Validate performs provider-scoped, cross-resource checks during pre-flight, before
//     any detach or mutation. It receives only the resources this provider claimed, plus
//     the full parsed manifest for cross-referencing other documents.
//   - Apply provisions the claimed resources against the ready cluster.
type Provider interface {
	Name() string
	Order() int
	Kinds() []string
	Validate(resources []manifest.RawResource, parsedManifest *manifest.ParsedManifest) error
	Apply(ctx context.Context, env Env, resources []manifest.RawResource) error
}
