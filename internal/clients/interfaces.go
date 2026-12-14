package clients

import (
	"context"
	"io"
)

// ClusterClient defines the cluster-level operations performed over a persistent RADOS connection.
type ClusterClient interface {
	Close()
	ClusterFSID() (string, error)
	ApplyOrchestratorSpecs(yamlPayload []byte) (string, error)
	ListOrchestratorServices(serviceType string) ([]byte, error)
	ListOrchestratorDaemons(daemonType string) ([]byte, error)
	ListOrchestratorHosts() ([]byte, error)
	ClusterStatusJSON() ([]byte, error)
	SetConfigKey(key string, payload []byte) error
	GetConfigKey(key string) ([]byte, bool, error)
}

// CommandRunner executes host binaries (such as cephadm) and Ceph CLI tools (with cephadm shell fallback).
type CommandRunner interface {
	RunHostCommand(ctx context.Context, binaryName string, args ...string) ([]byte, error)
	RunHostCommandStreaming(ctx context.Context, stdout io.Writer, stderr io.Writer, binaryName string, args ...string) error
	RunCephTool(ctx context.Context, toolName string, args ...string) ([]byte, error)
}
