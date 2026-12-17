// Package clientstest provides a shared, embeddable test double for clients.ClusterClient.
// It is imported only from *_test.go files. FakeClusterClient implements every ClusterClient
// method with a benign default; a test embeds it and shadows only the methods it needs, so the
// per-test fakes stay small and a change to the interface updates one place.
package clientstest

import "github.com/nizamial09/ceph-declarative/internal/clients"

// FakeClusterClient is a no-op clients.ClusterClient. All methods use value receivers so both
// value and pointer embedders inherit them, and a test overrides only the behavior it cares
// about by declaring the same method on its embedding type.
type FakeClusterClient struct{}

var _ clients.ClusterClient = FakeClusterClient{}

// Close does nothing.
func (FakeClusterClient) Close() {}

// ClusterFSID returns an empty FSID and no error.
func (FakeClusterClient) ClusterFSID() (string, error) { return "", nil }

// ApplyOrchestratorSpecs returns an empty status and no error.
func (FakeClusterClient) ApplyOrchestratorSpecs([]byte) (string, error) { return "", nil }

// ListOrchestratorServices returns an empty JSON array.
func (FakeClusterClient) ListOrchestratorServices(string) ([]byte, error) { return []byte("[]"), nil }

// ListOrchestratorHosts returns an empty JSON array.
func (FakeClusterClient) ListOrchestratorHosts() ([]byte, error) { return []byte("[]"), nil }

// ClusterStatusJSON returns an empty JSON object.
func (FakeClusterClient) ClusterStatusJSON() ([]byte, error) { return []byte("{}"), nil }
