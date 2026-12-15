package clients

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ceph/go-ceph/rados"
)

// ErrConnectionClosed is returned by RADOSClusterClient methods invoked after Close.
var ErrConnectionClosed = errors.New("rados connection is closed")

// RADOSClusterClient wraps a persistent librados connection for MON and MGR commands.
//
// All methods take the read side of mutex; Close takes the write side. This makes
// Close idempotent and guarantees it never shuts the connection down underneath an
// in-flight command (the write lock blocks until active readers drain). Callers that
// may abandon a hung command must therefore avoid calling Close from another goroutine
// while that command is still in librados — see cmd/cephdecl/status.go's single-owner
// actor, which serializes connect/query/close on one goroutine.
type RADOSClusterClient struct {
	mutex      sync.RWMutex
	connection *rados.Conn
}

// NewRADOSClusterClient opens a persistent RADOS connection using the given ceph.conf and keyring.
// When configPath is empty, librados loads the default /etc/ceph/ceph.conf.
func NewRADOSClusterClient(configPath string, keyringPath string, clientName string) (*RADOSClusterClient, error) {
	return newRADOSClusterClient(configPath, keyringPath, clientName, 0)
}

// NewRADOSClusterClientWithTimeout is like NewRADOSClusterClient but bounds the
// connect/mount phase with the given timeout (rounded to whole seconds, minimum 1s)
// via client_mount_timeout. It intentionally leaves rados_mon_op_timeout and
// rados_osd_op_timeout unset: an op timeout makes librados unwind a still-pending
// mgr/mon command and free its reply bufferlist, which crashes the dispatch thread
// (free(): invalid pointer) when the late reply finally arrives. Per-call deadlines
// must therefore be enforced on the Go side instead (see cmd/cephdecl/status.go).
//
// It is intended for short-lived, read-only probes such as `cephdecl status`
// enrichment where a hung monitor must not block the initial connect indefinitely.
func NewRADOSClusterClientWithTimeout(configPath string, keyringPath string, clientName string, timeout time.Duration) (*RADOSClusterClient, error) {
	return newRADOSClusterClient(configPath, keyringPath, clientName, timeout)
}

// radosConfigOption is a single librados config key/value pair.
type radosConfigOption struct {
	name  string
	value string
}

// timeoutConfigOptions returns the librados options that bound a short-lived probe for
// the given timeout (whole seconds, minimum 1; nil when timeout <= 0).
//
// It MUST return only connect/mount-phase bounds. It must never return
// rados_mon_op_timeout or rados_osd_op_timeout: an op timeout makes librados unwind a
// still-pending mgr/mon command and free its reply bufferlist, so the mgr's late reply
// dereferences freed memory and crashes the dispatch thread (free(): invalid pointer).
// This is extracted as a pure function so that invariant is unit-testable without a
// live cluster — see TestTimeoutConfigOptions.
func timeoutConfigOptions(timeout time.Duration) []radosConfigOption {
	if timeout <= 0 {
		return nil
	}
	seconds := int64(timeout.Seconds())
	if seconds < 1 {
		seconds = 1
	}
	return []radosConfigOption{
		{name: "client_mount_timeout", value: fmt.Sprintf("%d", seconds)},
	}
}

func newRADOSClusterClient(configPath string, keyringPath string, clientName string, timeout time.Duration) (*RADOSClusterClient, error) {
	var (
		connection *rados.Conn
		err        error
	)

	if clientName != "" {
		connection, err = rados.NewConnWithUser(clientName)
	} else {
		connection, err = rados.NewConn()
	}
	if err != nil {
		return nil, fmt.Errorf("failed to allocate rados connection handle: %w", err)
	}

	if configPath != "" {
		if err := connection.ReadConfigFile(configPath); err != nil {
			connection.Shutdown()
			return nil, fmt.Errorf("failed to read ceph config %q: %w", configPath, err)
		}
	} else {
		if err := connection.ReadDefaultConfigFile(); err != nil {
			connection.Shutdown()
			return nil, fmt.Errorf("failed to read default ceph config: %w", err)
		}
	}

	if keyringPath != "" {
		if err := connection.SetConfigOption("keyring", keyringPath); err != nil {
			connection.Shutdown()
			return nil, fmt.Errorf("failed to set keyring path %q: %w", keyringPath, err)
		}
	}

	for _, option := range timeoutConfigOptions(timeout) {
		if err := connection.SetConfigOption(option.name, option.value); err != nil {
			connection.Shutdown()
			return nil, fmt.Errorf("failed to set %s: %w", option.name, err)
		}
	}

	if err := connection.Connect(); err != nil {
		connection.Shutdown()
		return nil, fmt.Errorf("failed to connect to ceph cluster: %w", err)
	}

	return &RADOSClusterClient{connection: connection}, nil
}

// Close shuts down the underlying librados connection. It is idempotent and takes the
// write lock, so it waits for any in-flight command to return before shutting down and
// never races an active reader. A second call is a no-op.
func (client *RADOSClusterClient) Close() {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	if client.connection != nil {
		client.connection.Shutdown()
		client.connection = nil
	}
}

// ClusterFSID returns the live cluster FSID from the monitor map.
func (client *RADOSClusterClient) ClusterFSID() (string, error) {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	if client.connection == nil {
		return "", ErrConnectionClosed
	}
	return client.connection.GetFSID()
}

// ApplyOrchestratorSpecs streams HostSpec or ServiceSpec YAML directly to `ceph orch apply`.
func (client *RADOSClusterClient) ApplyOrchestratorSpecs(yamlPayload []byte) (string, error) {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	if client.connection == nil {
		return "", ErrConnectionClosed
	}
	commandJSON, err := json.Marshal(map[string]any{
		"prefix": "orch apply",
	})
	if err != nil {
		return "", fmt.Errorf("failed to marshal orch apply command: %w", err)
	}

	outputBuffer, statusInfo, err := client.connection.MgrCommandWithInputBuffer(
		[][]byte{commandJSON},
		yamlPayload,
	)
	if err != nil {
		return "", fmt.Errorf("orch apply failed (%s): %w", statusInfo, err)
	}

	return string(outputBuffer), nil
}

// ListOrchestratorServices queries `ceph orch ls --format=json`, optionally filtered by service_type.
func (client *RADOSClusterClient) ListOrchestratorServices(serviceType string) ([]byte, error) {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	if client.connection == nil {
		return nil, ErrConnectionClosed
	}
	command := map[string]any{
		"prefix": "orch ls",
		"format": "json",
	}
	if serviceType != "" {
		command["service_type"] = serviceType
	}

	commandJSON, err := json.Marshal(command)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal orch ls command: %w", err)
	}

	outputBuffer, statusInfo, err := client.connection.MgrCommand([][]byte{commandJSON})
	if err != nil {
		return nil, fmt.Errorf("orch ls failed (%s): %w", statusInfo, err)
	}

	return outputBuffer, nil
}

// ListOrchestratorDaemons queries `ceph orch ps --format=json`, optionally filtered by daemon_type.
func (client *RADOSClusterClient) ListOrchestratorDaemons(daemonType string) ([]byte, error) {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	if client.connection == nil {
		return nil, ErrConnectionClosed
	}
	command := map[string]any{
		"prefix": "orch ps",
		"format": "json",
	}
	if daemonType != "" {
		command["daemon_type"] = daemonType
	}

	commandJSON, err := json.Marshal(command)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal orch ps command: %w", err)
	}

	outputBuffer, statusInfo, err := client.connection.MgrCommand([][]byte{commandJSON})
	if err != nil {
		return nil, fmt.Errorf("orch ps failed (%s): %w", statusInfo, err)
	}

	return outputBuffer, nil
}

// ListOrchestratorHosts queries `ceph orch host ls --format=json`.
func (client *RADOSClusterClient) ListOrchestratorHosts() ([]byte, error) {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	if client.connection == nil {
		return nil, ErrConnectionClosed
	}
	commandJSON, err := json.Marshal(map[string]any{
		"prefix": "orch host ls",
		"format": "json",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal orch host ls command: %w", err)
	}

	outputBuffer, statusInfo, err := client.connection.MgrCommand([][]byte{commandJSON})
	if err != nil {
		return nil, fmt.Errorf("orch host ls failed (%s): %w", statusInfo, err)
	}

	return outputBuffer, nil
}

// ClusterStatusJSON queries `ceph status --format=json` from the active monitor.
func (client *RADOSClusterClient) ClusterStatusJSON() ([]byte, error) {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	if client.connection == nil {
		return nil, ErrConnectionClosed
	}
	commandJSON, err := json.Marshal(map[string]any{
		"prefix": "status",
		"format": "json",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal status command: %w", err)
	}

	outputBuffer, statusInfo, err := client.connection.MonCommand(commandJSON)
	if err != nil {
		return nil, fmt.Errorf("ceph status failed (%s): %w", statusInfo, err)
	}

	return outputBuffer, nil
}

// MonCommandJSON marshals the given command map to JSON and sends it to the monitor,
// returning the raw response buffer. It is a generic passthrough for mon-dispatched
// commands (e.g. "mgr module enable") that have no dedicated typed method. It is used by
// post-readiness resource providers (internal/resources/*) and is intentionally NOT part
// of the ClusterClient interface: providers obtain it via a narrow local interface plus a
// type assertion, so the core interface stays small and protocol-agnostic.
func (client *RADOSClusterClient) MonCommandJSON(command map[string]any) ([]byte, error) {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	if client.connection == nil {
		return nil, ErrConnectionClosed
	}
	commandJSON, err := json.Marshal(command)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal mon command: %w", err)
	}
	outputBuffer, statusInfo, err := client.connection.MonCommand(commandJSON)
	if err != nil {
		return nil, fmt.Errorf("mon command failed (%s): %w", statusInfo, err)
	}
	return outputBuffer, nil
}

// MgrCommandJSON marshals the given command map to JSON and sends it to the active mgr,
// returning the raw response buffer. It is a generic passthrough for mgr-dispatched
// commands (e.g. "rgw admin", "orch cert-store get cert") that have no dedicated typed
// method. Like MonCommandJSON it is deliberately outside the ClusterClient interface and
// reached via a narrow provider-local interface and type assertion.
func (client *RADOSClusterClient) MgrCommandJSON(command map[string]any) ([]byte, error) {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	if client.connection == nil {
		return nil, ErrConnectionClosed
	}
	commandJSON, err := json.Marshal(command)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal mgr command: %w", err)
	}
	outputBuffer, statusInfo, err := client.connection.MgrCommand([][]byte{commandJSON})
	if err != nil {
		return nil, fmt.Errorf("mgr command failed (%s): %w", statusInfo, err)
	}
	return outputBuffer, nil
}

// SetConfigKey writes a value into the MON config-key store (used for deployment checkpoints).
func (client *RADOSClusterClient) SetConfigKey(key string, payload []byte) error {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	if client.connection == nil {
		return ErrConnectionClosed
	}
	commandJSON, err := json.Marshal(map[string]any{
		"prefix": "config-key set",
		"key":    key,
	})
	if err != nil {
		return fmt.Errorf("failed to marshal config-key set command: %w", err)
	}

	_, statusInfo, err := client.connection.MonCommandWithInputBuffer(commandJSON, payload)
	if err != nil {
		return fmt.Errorf("config-key set %q failed (%s): %w", key, statusInfo, err)
	}

	return nil
}

// GetConfigKey reads a value from the MON config-key store.
// Returns (nil, false, nil) if the key does not exist.
func (client *RADOSClusterClient) GetConfigKey(key string) ([]byte, bool, error) {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	if client.connection == nil {
		return nil, false, ErrConnectionClosed
	}
	commandJSON, err := json.Marshal(map[string]any{
		"prefix": "config-key get",
		"key":    key,
	})
	if err != nil {
		return nil, false, fmt.Errorf("failed to marshal config-key get command: %w", err)
	}

	outputBuffer, statusInfo, err := client.connection.MonCommand(commandJSON)
	if err != nil {
		if errors.Is(err, rados.ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("config-key get %q failed (%s): %w", key, statusInfo, err)
	}

	return outputBuffer, true, nil
}
