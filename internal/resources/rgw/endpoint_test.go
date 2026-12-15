package rgw

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDiscoverRGWEndpointSingleDaemon(t *testing.T) {
	commander := &fakeCommander{
		daemonsJSON:  []byte(`[{"daemon_type":"rgw","daemon_id":"foo.h1","hostname":"h1","service_name":"rgw.foo","ports":[80],"status_desc":"running"}]`),
		hostsJSON:    []byte(`[{"hostname":"h1","addr":"10.0.0.5"}]`),
		servicesJSON: []byte(`[{"service_type":"rgw","service_name":"rgw.foo","service_id":"foo","spec":{"ssl":false,"rgw_frontend_port":80}}]`),
	}
	endpoint, err := discoverRGWEndpoint(commander, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if endpoint.url != "http://10.0.0.5:80" {
		t.Fatalf("unexpected endpoint url: %q", endpoint.url)
	}
}

func TestDiscoverRGWEndpointServiceIDFilter(t *testing.T) {
	commander := &fakeCommander{
		daemonsJSON: []byte(`[
			{"daemon_type":"rgw","daemon_id":"foo.h1","hostname":"h1","service_name":"rgw.foo","ports":[80],"status_desc":"running"},
			{"daemon_type":"rgw","daemon_id":"bar.h2","hostname":"h2","service_name":"rgw.bar","ports":[8080],"status_desc":"running"}
		]`),
		hostsJSON:    []byte(`[{"hostname":"h1","addr":"10.0.0.5"},{"hostname":"h2","addr":"10.0.0.6"}]`),
		servicesJSON: []byte(`[{"service_type":"rgw","service_name":"rgw.bar","service_id":"bar","spec":{"ssl":false}}]`),
	}
	endpoint, err := discoverRGWEndpoint(commander, "bar")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if endpoint.url != "http://10.0.0.6:8080" {
		t.Fatalf("service_id filter picked wrong daemon: %q", endpoint.url)
	}
}

func TestDiscoverRGWEndpointNoRunningDaemon(t *testing.T) {
	commander := &fakeCommander{
		daemonsJSON: []byte(`[{"daemon_type":"rgw","daemon_id":"foo.h1","hostname":"h1","service_name":"rgw.foo","ports":[80],"status_desc":"stopped"}]`),
	}
	_, err := discoverRGWEndpoint(commander, "")
	if err == nil {
		t.Fatal("expected error when no running RGW daemon exists")
	}
	if !strings.Contains(err.Error(), "no running RGW daemon") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDiscoverRGWEndpointServiceIDNotFound(t *testing.T) {
	commander := &fakeCommander{
		daemonsJSON: []byte(`[{"daemon_type":"rgw","daemon_id":"foo.h1","hostname":"h1","service_name":"rgw.foo","ports":[80],"status_desc":"running"}]`),
	}
	_, err := discoverRGWEndpoint(commander, "missing")
	if err == nil || !strings.Contains(err.Error(), "rgw.missing") {
		t.Fatalf("expected service-specific error, got %v", err)
	}
}

func TestDiscoverRGWEndpointIPv6Brackets(t *testing.T) {
	commander := &fakeCommander{
		daemonsJSON:  []byte(`[{"daemon_type":"rgw","daemon_id":"foo.h1","hostname":"h1","service_name":"rgw.foo","ports":[80],"status_desc":"running"}]`),
		hostsJSON:    []byte(`[{"hostname":"h1","addr":"fd00::5"}]`),
		servicesJSON: []byte(`[{"service_type":"rgw","service_name":"rgw.foo","service_id":"foo","spec":{"ssl":false}}]`),
	}
	endpoint, err := discoverRGWEndpoint(commander, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if endpoint.url != "http://[fd00::5]:80" {
		t.Fatalf("IPv6 address not bracketed: %q", endpoint.url)
	}
}

func TestDiscoverRGWEndpointTLSConfiguresRootCA(t *testing.T) {
	caPEM := generateTestCertPEM(t)
	commander := &fakeCommander{
		daemonsJSON:  []byte(`[{"daemon_type":"rgw","daemon_id":"foo.h1","hostname":"h1","service_name":"rgw.foo","ports":[443],"status_desc":"running"}]`),
		hostsJSON:    []byte(`[{"hostname":"h1","addr":"10.0.0.5"}]`),
		servicesJSON: []byte(`[{"service_type":"rgw","service_name":"rgw.foo","service_id":"foo","spec":{"ssl":true,"rgw_frontend_port":443}}]`),
		mgrFunc: func(command map[string]any) ([]byte, error) {
			if command["prefix"] == "orch cert-store get cert" {
				return caPEM, nil
			}
			return nil, fmt.Errorf("unexpected mgr command: %v", command["prefix"])
		},
	}
	endpoint, err := discoverRGWEndpoint(commander, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(endpoint.url, "https://") {
		t.Fatalf("expected https endpoint, got %q", endpoint.url)
	}
	transport, ok := endpoint.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", endpoint.httpClient.Transport)
	}
	if transport.TLSClientConfig == nil || transport.TLSClientConfig.RootCAs == nil {
		t.Fatal("expected custom RootCAs to be configured for TLS endpoint")
	}
	if endpoint.httpClient.Timeout != httpRequestTimeout {
		t.Fatalf("expected request timeout %v, got %v", httpRequestTimeout, endpoint.httpClient.Timeout)
	}
}

func TestDiscoverRGWEndpointTLSWithoutCAFallsBackToSystemRoots(t *testing.T) {
	commander := &fakeCommander{
		daemonsJSON:  []byte(`[{"daemon_type":"rgw","daemon_id":"foo.h1","hostname":"h1","service_name":"rgw.foo","ports":[443],"status_desc":"running"}]`),
		hostsJSON:    []byte(`[{"hostname":"h1","addr":"10.0.0.5"}]`),
		servicesJSON: []byte(`[{"service_type":"rgw","service_name":"rgw.foo","service_id":"foo","spec":{"ssl":true}}]`),
		mgrFunc: func(map[string]any) ([]byte, error) {
			return nil, fmt.Errorf("cert not found")
		},
	}
	endpoint, err := discoverRGWEndpoint(commander, "")
	if err != nil {
		t.Fatalf("CA fetch failure must not abort apply: %v", err)
	}
	transport := endpoint.httpClient.Transport.(*http.Transport)
	if transport.TLSClientConfig != nil && transport.TLSClientConfig.RootCAs != nil {
		t.Fatal("expected system roots (nil RootCAs) when CA fetch fails")
	}
}

// generateTestCertPEM creates a throwaway self-signed certificate in PEM form for trust-pool
// assertions. It is never used for a real connection.
func generateTestCertPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("key gen: %v", err)
	}
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "cephdecl-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("cert gen: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
