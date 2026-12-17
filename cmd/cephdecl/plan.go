package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/nizamial09/ceph-declarative/internal/clients"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/orchestrator"
	"github.com/nizamial09/ceph-declarative/internal/plan"
)

// runPlan implements `cephdecl plan`: a read-only, synchronous dry-run preview. It reuses the exact
// same manifest loading, FSID resolution, and provider validation as `apply`'s foreground
// pre-flight, then delegates to orchestrator.Plan (which performs no mutation and spawns no worker)
// and prints the resulting plan to stdout. Validation/connection errors go to stderr via main.
func runPlan(args []string) error {
	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	var manifestPaths repeatedPaths
	flags.Var(&manifestPaths, "f", "Path to a manifest YAML file or directory (repeatable: -f a.yaml -f dir/)")
	flags.Var(&manifestPaths, "file", "Alias for -f")
	fsidFlag := flags.String("fsid", "", "Target cluster FSID (UUID)")
	configPath := flags.String("config", "/etc/ceph/ceph.conf", "Path to ceph.conf for the read-only RADOS connection")
	keyringPath := flags.String("keyring", "/etc/ceph/ceph.client.admin.keyring", "Path to CephX admin keyring")
	asJSON := flags.Bool("json", false, "Emit the plan as a single machine-readable JSON document")
	verbose := flags.Bool("verbose", false, "List every individual resource and its details instead of the compact summary")
	flags.BoolVar(verbose, "v", false, "Shorthand for --verbose")

	if err := flags.Parse(args); err != nil {
		return err
	}
	if len(manifestPaths) == 0 {
		return fmt.Errorf("missing required flag: -f <manifest.yaml|dir> (repeatable)")
	}

	var explicitFSID string
	if *fsidFlag != "" {
		normalized, err := manifest.ValidateUUID(*fsidFlag)
		if err != nil {
			return fmt.Errorf("invalid --fsid: %w", err)
		}
		explicitFSID = normalized
	}

	absManifestPaths, err := resolveManifestPaths(manifestPaths)
	if err != nil {
		return err
	}

	parsedManifest, err := manifest.LoadManifests(absManifestPaths)
	if err != nil {
		return fmt.Errorf("manifest load failed: %w", err)
	}
	if manifestIsEmpty(parsedManifest) {
		return fmt.Errorf("manifest declares nothing to plan: no ClusterSpec, HostSpec, ServiceSpec, or logical resources")
	}

	fsid, err := resolveTargetFSID(parsedManifest, explicitFSID)
	if err != nil {
		return err
	}

	// Resolve config/keyring so an externally bootstrapped cluster connects seamlessly (same rule
	// as apply): explicit flags win, otherwise discovery picks /etc/ceph or /var/lib/ceph/<fsid>.
	resolvedConfigPath, resolvedKeyringPath := resolveConnectionPaths(flags, fsid, *configPath, *keyringPath)

	registry := resourceRegistry()
	if err := registry.Validate(parsedManifest.Resources, parsedManifest); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	result, err := orchestrator.Plan(ctx, orchestrator.PlanOptions{
		ParsedManifest:     parsedManifest,
		TargetFSID:         fsid,
		Registry:           registry,
		DiscoverLocalFSIDs: discoverLocalClusterFSIDs,
		Connect: func() (clients.ClusterClient, error) {
			return clients.NewRADOSClusterClient(resolvedConfigPath, resolvedKeyringPath, "admin")
		},
	})
	if err != nil {
		return err
	}

	if *asJSON {
		payload, err := plan.FormatJSON(result)
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stdout, string(payload))
		return nil
	}

	fmt.Fprint(os.Stdout, plan.FormatText(result, plan.FormatOptions{Verbose: *verbose}))
	return nil
}
