package rgw

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// rootCACertName is the cephadm-managed cluster root CA stored in the orchestrator cert store.
const rootCACertName = "cephadm_root_ca_cert"

// httpRequestTimeout bounds every Admin Ops API request so a wedged RGW cannot hang apply.
const httpRequestTimeout = 30 * time.Second

// rgwEndpoint is a resolved, reachable RGW Admin Ops API target plus the HTTP client
// configured for it (custom root CA when the service terminates TLS).
type rgwEndpoint struct {
	url        string
	httpClient *http.Client
}

// orchDaemon is the subset of `orch ps` JSON the provider reads.
type orchDaemon struct {
	DaemonType  string `json:"daemon_type"`
	DaemonID    string `json:"daemon_id"`
	Hostname    string `json:"hostname"`
	ServiceName string `json:"service_name"`
	Ports       []int  `json:"ports"`
	Status      int    `json:"status"`
	StatusDesc  string `json:"status_desc"`
}

func (d orchDaemon) running() bool {
	return strings.EqualFold(d.StatusDesc, "running") || d.Status == 1
}

// orchHost is the subset of `orch host ls` JSON the provider reads.
type orchHost struct {
	Hostname string `json:"hostname"`
	Addr     string `json:"addr"`
}

// orchService is the subset of `orch ls` JSON the provider reads (for TLS and fallback port).
type orchService struct {
	ServiceType string `json:"service_type"`
	ServiceName string `json:"service_name"`
	ServiceID   string `json:"service_id"`
	Spec        struct {
		SSL             bool `json:"ssl"`
		RGWFrontendPort int  `json:"rgw_frontend_port"`
	} `json:"spec"`
}

// discoverRGWEndpoint selects a running RGW daemon (optionally constrained to a service_id),
// resolves its host IP and bound port, determines TLS from the service spec, and returns a
// ready-to-use endpoint. When TLS is on it best-effort configures the cluster root CA.
func discoverRGWEndpoint(commander clusterCommander, serviceID string) (rgwEndpoint, error) {
	daemonsJSON, err := commander.ListOrchestratorDaemons("rgw")
	if err != nil {
		return rgwEndpoint{}, fmt.Errorf("failed to list RGW daemons: %w", err)
	}
	var daemons []orchDaemon
	if err := json.Unmarshal(daemonsJSON, &daemons); err != nil {
		return rgwEndpoint{}, fmt.Errorf("failed to parse RGW daemon list: %w", err)
	}

	daemon, err := selectRGWDaemon(daemons, serviceID)
	if err != nil {
		return rgwEndpoint{}, err
	}

	hostsJSON, err := commander.ListOrchestratorHosts()
	if err != nil {
		return rgwEndpoint{}, fmt.Errorf("failed to list cluster hosts: %w", err)
	}
	var hosts []orchHost
	if err := json.Unmarshal(hostsJSON, &hosts); err != nil {
		return rgwEndpoint{}, fmt.Errorf("failed to parse cluster host list: %w", err)
	}
	hostAddr, err := addressForHost(hosts, daemon.Hostname)
	if err != nil {
		return rgwEndpoint{}, err
	}

	service, err := serviceForDaemon(commander, daemon.ServiceName)
	if err != nil {
		return rgwEndpoint{}, err
	}

	port := daemonPort(daemon, service)
	if port == 0 {
		return rgwEndpoint{}, fmt.Errorf("could not determine a bound port for RGW daemon %q on %s", daemon.DaemonID, daemon.Hostname)
	}

	useTLS := service.Spec.SSL
	scheme := "http"
	if useTLS {
		scheme = "https"
	}
	endpointURL := fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(hostAddr, strconv.Itoa(port)))

	httpClient, err := buildHTTPClient(commander, useTLS)
	if err != nil {
		return rgwEndpoint{}, err
	}
	return rgwEndpoint{url: endpointURL, httpClient: httpClient}, nil
}

// selectRGWDaemon picks the target daemon: when serviceID is set, the first running daemon of
// service rgw.<serviceID>; otherwise the first running RGW daemon overall.
func selectRGWDaemon(daemons []orchDaemon, serviceID string) (orchDaemon, error) {
	wantService := ""
	if serviceID != "" {
		wantService = "rgw." + serviceID
	}
	for _, daemon := range daemons {
		if daemon.DaemonType != "" && daemon.DaemonType != "rgw" {
			continue
		}
		if !daemon.running() {
			continue
		}
		if wantService != "" && daemon.ServiceName != wantService {
			continue
		}
		return daemon, nil
	}
	if serviceID != "" {
		return orchDaemon{}, fmt.Errorf("no running RGW daemon found for service rgw.%s; ensure the service is deployed and healthy", serviceID)
	}
	return orchDaemon{}, fmt.Errorf("no running RGW daemon found in the cluster; declare and deploy an rgw service before RGWUser resources")
}

// addressForHost resolves a daemon's host to its cluster address.
func addressForHost(hosts []orchHost, hostname string) (string, error) {
	for _, host := range hosts {
		if host.Hostname == hostname {
			if strings.TrimSpace(host.Addr) != "" {
				return host.Addr, nil
			}
			return hostname, nil
		}
	}
	// No matching host record: fall back to the daemon hostname itself (may be resolvable).
	if hostname != "" {
		return hostname, nil
	}
	return "", fmt.Errorf("could not resolve an address for the selected RGW daemon host")
}

// serviceForDaemon returns the orch service matching the daemon's service_name.
func serviceForDaemon(commander clusterCommander, serviceName string) (orchService, error) {
	servicesJSON, err := commander.ListOrchestratorServices("rgw")
	if err != nil {
		return orchService{}, fmt.Errorf("failed to list RGW services: %w", err)
	}
	var services []orchService
	if err := json.Unmarshal(servicesJSON, &services); err != nil {
		return orchService{}, fmt.Errorf("failed to parse RGW service list: %w", err)
	}
	for _, service := range services {
		if service.ServiceName == serviceName {
			return service, nil
		}
	}
	// Not finding the service spec is not fatal: default to plaintext with the daemon port.
	return orchService{}, nil
}

// daemonPort returns the daemon's first bound port, falling back to the service's configured
// frontend port.
func daemonPort(daemon orchDaemon, service orchService) int {
	if len(daemon.Ports) > 0 && daemon.Ports[0] > 0 {
		return daemon.Ports[0]
	}
	return service.Spec.RGWFrontendPort
}

// buildHTTPClient returns an HTTP client with a request timeout. When TLS is enabled it
// best-effort fetches the cluster root CA and trusts it; failure to fetch the CA falls back to
// the system trust store rather than aborting apply.
func buildHTTPClient(commander clusterCommander, useTLS bool) (*http.Client, error) {
	transport := &http.Transport{}
	if useTLS {
		if caPEM, err := fetchRootCA(commander); err == nil && len(caPEM) > 0 {
			pool := x509.NewCertPool()
			if pool.AppendCertsFromPEM(caPEM) {
				transport.TLSClientConfig = &tls.Config{RootCAs: pool}
			}
		}
	}
	return &http.Client{Timeout: httpRequestTimeout, Transport: transport}, nil
}

// fetchRootCA retrieves the cephadm root CA PEM from the orchestrator cert store.
func fetchRootCA(commander clusterCommander) ([]byte, error) {
	output, err := commander.MgrCommandJSON(map[string]any{
		"prefix":    "orch cert-store get cert",
		"cert_name": rootCACertName,
	})
	if err != nil {
		return nil, err
	}
	return []byte(strings.TrimSpace(string(output))), nil
}
