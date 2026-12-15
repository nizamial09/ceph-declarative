package manifest

import "strings"

type ClusterSpec struct {
	Kind string             `yaml:"kind"`
	Spec ClusterSpecDetails `yaml:"spec"`
}

// ClusterRef is a standalone FSID-pinning document for Day-2 / GitOps manifests that target an
// existing cluster without redeclaring (or bootstrapping) it. Multiple ClusterRef documents are
// allowed across split files only if they agree on the same normalized FSID.
type ClusterRef struct {
	Kind string         `yaml:"kind"`
	Spec ClusterRefSpec `yaml:"spec"`
}

type ClusterRefSpec struct {
	FSID string `yaml:"fsid"`
}

type ClusterSpecDetails struct {
	FSID             string                       `yaml:"fsid"`
	Image            string                       `yaml:"image"`
	BootstrapHost    BootstrapHostConfig          `yaml:"bootstrap_host"`
	Network          ClusterNetworkConfig         `yaml:"network"`
	BootstrapOptions map[string]any               `yaml:"bootstrap_options"`
	Config           map[string]map[string]string `yaml:"config"`
}

type BootstrapHostConfig struct {
	Hostname string `yaml:"hostname"`
	MonIP    string `yaml:"mon_ip"`
}

type ClusterNetworkConfig struct {
	PublicNetwork  string `yaml:"public_network"`
	ClusterNetwork string `yaml:"cluster_network"`
}

type RegistryAuthConfig struct {
	URL      string `yaml:"url"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type BootstrapFlagOptions struct {
	SkipMonitoringStack      bool   `yaml:"skip_monitoring_stack"`
	InitialDashboardPassword string `yaml:"initial_dashboard_password"`
	AllowFQDNHostname        bool   `yaml:"allow_fqdn_hostname"`
}

type OrchestratorDocument struct {
	ServiceType string
	ServiceID   string
	ServiceName string
	// Hostname is set only for host specs (service_type: host); empty otherwise.
	Hostname       string
	PlacementCount int
	RawYAML        []byte
	// SourceFile is the path of the manifest file this document was read from, used for
	// error attribution when multiple files or a directory are loaded.
	SourceFile string
}

// RawResource is a declarative resource document whose kind is not handled by the core
// parser (i.e. not ClusterSpec and not a native cephadm service_type spec). The parser
// preserves only the kind and the raw YAML bytes; interpretation and validation belong to
// the resource provider registered for the kind. DocIndex is the 1-based position of the
// document within its YAML file, used to reference the exact document in errors.
type RawResource struct {
	Kind     string
	DocIndex int
	RawYAML  []byte
	// SourceFile is the path of the manifest file this document was read from, used for
	// error attribution when multiple files or a directory are loaded.
	SourceFile string
}

// ParsedManifest is the validated, categorized result of loading one or more YAML files.
type ParsedManifest struct {
	TargetFSID   string
	ClusterSpec  *ClusterSpec
	HostSpecs    []OrchestratorDocument
	ServiceSpecs []OrchestratorDocument
	Resources    []RawResource
}

// ExpectedHosts returns the deduplicated set of hostnames the manifest expects to be part
// of the cluster: the ClusterSpec bootstrap host plus every declared HostSpec, in first-seen
// order. A bootstrap-only manifest (no HostSpecs) yields a single host. Hosts named both in
// the bootstrap host and a HostSpec are counted once.
func (manifest *ParsedManifest) ExpectedHosts() []string {
	seen := make(map[string]bool)
	var hosts []string
	addHost := func(name string) {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" || seen[trimmed] {
			return
		}
		seen[trimmed] = true
		hosts = append(hosts, trimmed)
	}
	if manifest.ClusterSpec != nil {
		addHost(manifest.ClusterSpec.Spec.BootstrapHost.Hostname)
	}
	for _, host := range manifest.HostSpecs {
		addHost(host.Hostname)
	}
	return hosts
}

func (manifest *ParsedManifest) ServicesByType(serviceType string) []OrchestratorDocument {
	var matchingServices []OrchestratorDocument
	for _, service := range manifest.ServiceSpecs {
		if service.ServiceType == serviceType {
			matchingServices = append(matchingServices, service)
		}
	}
	return matchingServices
}
