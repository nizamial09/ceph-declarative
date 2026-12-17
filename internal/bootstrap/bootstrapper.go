package bootstrap

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"

	"github.com/nizamial09/ceph-declarative/internal/clients"
	"github.com/nizamial09/ceph-declarative/internal/discovery"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/ui"
)

const (
	defaultCephDataDir      = "/var/lib/ceph"
	defaultOSTreeMarkerPath = "/run/ostree-booted"
	defaultCephadmBinary    = "cephadm"
)

var reservedBootstrapFlags = map[string]bool{
	"image":           true,
	"mon-ip":          true,
	"fsid":            true,
	"cluster-network": true,
	"config":          true,
}

// BootstrapResult reports whether cluster bootstrap ran or was safely skipped.
type BootstrapResult struct {
	AlreadyBootstrapped bool
	FSID                string
}

// Bootstrapper manages idempotent cluster bootstrapping and FSID verification.
type Bootstrapper struct {
	commandRunner    clients.CommandRunner
	reporter         ui.Reporter
	CephDataDir      string
	OSTreeMarkerPath string
	CephadmBinary    string
}

// NewBootstrapper creates a Bootstrapper with standard Linux/Ceph host paths. A nil
// reporter is treated as ui.Discard so callers (and tests) may omit it.
func NewBootstrapper(commandRunner clients.CommandRunner, reporter ui.Reporter) *Bootstrapper {
	if reporter == nil {
		reporter = ui.Discard()
	}
	return &Bootstrapper{
		commandRunner:    commandRunner,
		reporter:         reporter,
		CephDataDir:      defaultCephDataDir,
		OSTreeMarkerPath: defaultOSTreeMarkerPath,
		CephadmBinary:    defaultCephadmBinary,
	}
}

// EnsureClusterBootstrapped checks local monitor state and runs `cephadm bootstrap`
// only if the target FSID has not been bootstrapped on this host yet.
func (bootstrapper *Bootstrapper) EnsureClusterBootstrapped(
	ctx context.Context,
	parsedManifest *manifest.ParsedManifest,
) (*BootstrapResult, error) {
	existingFSIDs, err := bootstrapper.discoverLocalMonitorFSIDs()
	if err != nil {
		return nil, fmt.Errorf("failed to inspect existing cluster state in %s: %w", bootstrapper.CephDataDir, err)
	}

	targetFSID := parsedManifest.TargetFSID

	// Guard against accidentally bootstrapping or applying against a host running a different
	// cluster. A host may run more than one cluster, so scan all existing FSIDs for an exact match
	// to the target first (idempotent: our cluster is already bootstrapped here), and only report a
	// conflict when none of them match.
	if len(existingFSIDs) > 0 {
		if targetFSID == "" {
			// No explicit target: adopt the single local cluster (multi-cluster disambiguation
			// happens earlier during FSID resolution).
			return &BootstrapResult{AlreadyBootstrapped: true, FSID: existingFSIDs[0]}, nil
		}
		for _, existingFSID := range existingFSIDs {
			if existingFSID == targetFSID {
				return &BootstrapResult{AlreadyBootstrapped: true, FSID: existingFSID}, nil
			}
		}
		return nil, fmt.Errorf(
			"host already runs a different Ceph cluster (found FSID(s) %s, manifest targets %q)",
			strings.Join(existingFSIDs, ", "),
			targetFSID,
		)
	}

	// No local monitor found; ClusterSpec is required to bootstrap a new cluster.
	if parsedManifest.ClusterSpec == nil {
		return nil, fmt.Errorf(
			"no bootstrapped cluster found in %s and no ClusterSpec provided in manifest",
			bootstrapper.CephDataDir,
		)
	}

	clusterDetails := parsedManifest.ClusterSpec.Spec
	if strings.TrimSpace(clusterDetails.BootstrapHost.MonIP) == "" {
		return nil, fmt.Errorf("ClusterSpec requires spec.bootstrap_host.mon_ip to bootstrap a new cluster")
	}

	var tempConfigPath string
	iniContent := buildInitialCephConfigINI(clusterDetails)
	if iniContent != "" {
		tempFile, err := os.CreateTemp("", "ceph-declarative-bootstrap-*.conf")
		if err != nil {
			return nil, fmt.Errorf("failed to create temporary bootstrap ceph.conf: %w", err)
		}
		tempConfigPath = tempFile.Name()
		defer os.Remove(tempConfigPath)

		if err := tempFile.Chmod(0600); err != nil {
			tempFile.Close()
			return nil, fmt.Errorf("failed to restrict permissions on temporary ceph.conf: %w", err)
		}
		if _, err := tempFile.WriteString(iniContent); err != nil {
			tempFile.Close()
			return nil, fmt.Errorf("failed to write temporary ceph.conf: %w", err)
		}
		if err := tempFile.Close(); err != nil {
			return nil, fmt.Errorf("failed to close temporary ceph.conf: %w", err)
		}
	}

	bootstrapArgs, err := bootstrapper.buildCephadmBootstrapArgs(clusterDetails, tempConfigPath)
	if err != nil {
		return nil, fmt.Errorf("failed to build cephadm bootstrap arguments: %w", err)
	}

	cephadmBinary := bootstrapper.CephadmBinary
	if cephadmBinary == "" {
		cephadmBinary = defaultCephadmBinary
	}

	bootstrapper.reporter.Event("bootstrapping cluster", slog.String("mon_ip", clusterDetails.BootstrapHost.MonIP))

	// Stream cephadm's stdout/stderr through the reporter so each line is tagged and
	// rendered consistently with our own output (and emitted as structured JSON under
	// --log-format json instead of raw passthrough).
	cephadmStdout, cephadmStderr := bootstrapper.reporter.StreamWriters("cephadm")
	runErr := bootstrapper.commandRunner.RunHostCommandStreaming(ctx, cephadmStdout, cephadmStderr, cephadmBinary, bootstrapArgs...)
	flushStreamWriter(cephadmStdout)
	flushStreamWriter(cephadmStderr)
	if runErr != nil {
		return nil, fmt.Errorf("cephadm bootstrap failed: %w", runErr)
	}

	return &BootstrapResult{
		AlreadyBootstrapped: false,
		FSID:                clusterDetails.FSID,
	}, nil
}

// VerifyLiveClusterFSID confirms that the live RADOS connection matches the manifest's target FSID.
func VerifyLiveClusterFSID(clusterClient clients.ClusterClient, expectedFSID string) (string, error) {
	liveFSID, err := clusterClient.ClusterFSID()
	if err != nil {
		return "", fmt.Errorf("failed to read the live cluster FSID: %w", err)
	}

	trimmedLiveFSID := strings.TrimSpace(liveFSID)
	trimmedExpectedFSID := strings.TrimSpace(expectedFSID)

	if trimmedExpectedFSID != "" && trimmedLiveFSID != trimmedExpectedFSID {
		return "", fmt.Errorf(
			"live cluster FSID mismatch: connected to %q, but manifest targets %q",
			trimmedLiveFSID,
			trimmedExpectedFSID,
		)
	}

	return trimmedLiveFSID, nil
}

func (bootstrapper *Bootstrapper) discoverLocalMonitorFSIDs() ([]string, error) {
	dataDir := bootstrapper.CephDataDir
	if dataDir == "" {
		dataDir = defaultCephDataDir
	}
	return DiscoverLocalClusterFSIDsIn(dataDir)
}

// DiscoverLocalClusterFSIDs returns the FSIDs of Ceph clusters present under the standard host data
// directory. It is the source of truth for selecting a Day-2 target when no ClusterSpec, --fsid, or
// ClusterRef pins one. A missing data directory yields an empty slice.
func DiscoverLocalClusterFSIDs() ([]string, error) {
	return DiscoverLocalClusterFSIDsIn(defaultCephDataDir)
}

// DiscoverLocalClusterFSIDsIn returns the FSIDs of UUID-named, non-empty cluster directories under
// dataDir, delegating to the shared read-only discovery helper so all cluster-existence checks use
// one implementation. Exposed with an explicit directory so it is unit-testable.
func DiscoverLocalClusterFSIDsIn(dataDir string) ([]string, error) {
	return discovery.CephDataDirFSIDs(dataDir)
}

func (bootstrapper *Bootstrapper) buildCephadmBootstrapArgs(
	clusterDetails manifest.ClusterSpecDetails,
	configFilePath string,
) ([]string, error) {
	var args []string

	// --image is a top-level cephadm option and must precede the "bootstrap" subcommand.
	if clusterDetails.Image != "" {
		args = append(args, "--image", clusterDetails.Image)
	}

	args = append(args, "bootstrap", "--mon-ip", clusterDetails.BootstrapHost.MonIP)

	if clusterDetails.FSID != "" {
		args = append(args, "--fsid", clusterDetails.FSID)
	}
	if clusterDetails.Network.ClusterNetwork != "" {
		args = append(args, "--cluster-network", clusterDetails.Network.ClusterNetwork)
	}
	if configFilePath != "" {
		args = append(args, "--config", configFilePath)
	}

	optionFlags, hasSkipPrepareHost, err := buildGenericBootstrapOptionArgs(clusterDetails.BootstrapOptions)
	if err != nil {
		return nil, err
	}

	// Automatically skip host package preparation on immutable RHEL Image Mode / ostree hosts
	// unless the user already declared skip_prepare_host explicitly.
	if bootstrapper.isOSTreeHost() && !hasSkipPrepareHost {
		args = append(args, "--skip-prepare-host")
	}

	args = append(args, optionFlags...)
	return args, nil
}

func buildGenericBootstrapOptionArgs(options map[string]any) ([]string, bool, error) {
	if len(options) == 0 {
		return nil, false, nil
	}

	sortedKeys := make([]string, 0, len(options))
	for rawKey := range options {
		sortedKeys = append(sortedKeys, rawKey)
	}
	sort.Strings(sortedKeys)

	var args []string
	hasSkipPrepareHost := false

	for _, rawKey := range sortedKeys {
		flagName := normalizeBootstrapFlagName(rawKey)
		if flagName == "" {
			return nil, false, fmt.Errorf("empty flag name in bootstrap_options")
		}
		if reservedBootstrapFlags[flagName] {
			return nil, false, fmt.Errorf("bootstrap_options cannot set reserved flag %q; use the top-level ClusterSpec field instead", rawKey)
		}
		if flagName == "skip-prepare-host" {
			hasSkipPrepareHost = true
		}

		flagArgs, err := formatBootstrapFlagArgs(flagName, options[rawKey])
		if err != nil {
			return nil, false, fmt.Errorf("invalid value for bootstrap_options.%s: %w", rawKey, err)
		}
		args = append(args, flagArgs...)
	}

	return args, hasSkipPrepareHost, nil
}

func normalizeBootstrapFlagName(rawKey string) string {
	trimmed := strings.TrimSpace(rawKey)
	trimmed = strings.TrimLeft(trimmed, "-")
	return strings.ReplaceAll(trimmed, "_", "-")
}

func formatBootstrapFlagArgs(flagName string, rawValue any) ([]string, error) {
	cliFlag := "--" + flagName

	switch typedValue := rawValue.(type) {
	case nil:
		return nil, nil
	case bool:
		if typedValue {
			return []string{cliFlag}, nil
		}
		return nil, nil
	case string:
		if typedValue == "" {
			return nil, nil
		}
		return []string{cliFlag, typedValue}, nil
	case int, int64, uint64, float64:
		return []string{cliFlag, fmt.Sprintf("%v", typedValue)}, nil
	case []any:
		var repeatedArgs []string
		for _, element := range typedValue {
			elementArgs, err := formatBootstrapFlagArgs(flagName, element)
			if err != nil {
				return nil, err
			}
			repeatedArgs = append(repeatedArgs, elementArgs...)
		}
		return repeatedArgs, nil
	default:
		return nil, fmt.Errorf("unsupported type %T (expected bool, string, number, or list)", rawValue)
	}
}

// flushStreamWriter flushes any trailing partial line held by a reporter stream writer.
func flushStreamWriter(writer io.Writer) {
	if closer, ok := writer.(io.Closer); ok {
		_ = closer.Close()
	}
}

func (bootstrapper *Bootstrapper) isOSTreeHost() bool {
	markerPath := bootstrapper.OSTreeMarkerPath
	if markerPath == "" {
		markerPath = defaultOSTreeMarkerPath
	}
	_, err := os.Stat(markerPath)
	return err == nil
}

func buildInitialCephConfigINI(clusterDetails manifest.ClusterSpecDetails) string {
	mergedSections := make(map[string]map[string]string)

	for sectionName, sectionSettings := range clusterDetails.Config {
		mergedSections[sectionName] = make(map[string]string, len(sectionSettings))
		for key, value := range sectionSettings {
			mergedSections[sectionName][key] = value
		}
	}

	if clusterDetails.Network.PublicNetwork != "" {
		if mergedSections["global"] == nil {
			mergedSections["global"] = make(map[string]string)
		}
		if _, exists := mergedSections["global"]["public_network"]; !exists {
			mergedSections["global"]["public_network"] = clusterDetails.Network.PublicNetwork
		}
	}

	if len(mergedSections) == 0 {
		return ""
	}

	sectionNames := make([]string, 0, len(mergedSections))
	for sectionName := range mergedSections {
		sectionNames = append(sectionNames, sectionName)
	}
	sort.Strings(sectionNames)

	var builder strings.Builder
	for _, sectionName := range sectionNames {
		settings := mergedSections[sectionName]
		if len(settings) == 0 {
			continue
		}

		builder.WriteString(fmt.Sprintf("[%s]\n", sectionName))

		settingKeys := make([]string, 0, len(settings))
		for key := range settings {
			settingKeys = append(settingKeys, key)
		}
		sort.Strings(settingKeys)

		for _, key := range settingKeys {
			builder.WriteString(fmt.Sprintf("    %s = %s\n", key, settings[key]))
		}
		builder.WriteString("\n")
	}

	return builder.String()
}
