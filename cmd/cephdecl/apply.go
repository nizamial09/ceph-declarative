package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/discovery"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/runstate"
	"github.com/nizamial09/ceph-declarative/internal/ui"
)

// applyConfig is the resolved set of inputs shared by the foreground path and the
// detached worker. It holds only paths and scalars — never secret values.
type applyConfig struct {
	manifestPaths []string
	configPath    string
	keyringPath   string
	stateDir      string
	fsid          string
	runID         string
	minOSDs       int
	hostBatchSize int
	timeout       time.Duration
	logLevel      slog.Level
	logFormat     ui.Format
}

// workerArgs builds the argv for the hidden __worker self-exec. No secrets appear
// here: the manifest files (which may carry passwords) are referenced by path only, and every
// path is absolute so the detached worker sees the same set regardless of working directory.
func (c applyConfig) workerArgs() []string {
	args := []string{
		workerSubcommand,
		"--fsid", c.fsid,
		"--run-id", c.runID,
	}
	for _, path := range c.manifestPaths {
		args = append(args, "-f", path)
	}
	args = append(args,
		"--config", c.configPath,
		"--keyring", c.keyringPath,
		"--min-osds", strconv.Itoa(c.minOSDs),
		"--host-batch-size", strconv.Itoa(c.hostBatchSize),
		"--timeout", c.timeout.String(),
		"--state-dir", c.stateDir,
	)
	return args
}

// discoverLocalClusterFSIDs is the source for Day-2 FSID auto-detection; overridable in tests. It
// uses the unified read-only discovery so externally bootstrapped clusters (cephadm,
// cephadm-ansible) are recognized identically to cephdecl-created ones.
var discoverLocalClusterFSIDs = func() ([]string, error) {
	clusters, err := discovery.Discover(discovery.Options{StateDir: runstate.DefaultRoot})
	if err != nil {
		return nil, err
	}
	return discovery.FSIDs(clusters), nil
}

const workerSubcommand = "__worker"

func runApply(args []string) error {
	flags := flag.NewFlagSet("apply", flag.ContinueOnError)
	var manifestPaths repeatedPaths
	flags.Var(&manifestPaths, "f", "Path to a manifest YAML file or directory (repeatable: -f a.yaml -f dir/)")
	flags.Var(&manifestPaths, "file", "Alias for -f")
	fsidFlag := flags.String("fsid", "", "Target cluster FSID (UUID); required for Day-2 applies on hosts with multiple clusters")
	configPath := flags.String("config", "/etc/ceph/ceph.conf", "Path to ceph.conf for RADOS connection")
	keyringPath := flags.String("keyring", "/etc/ceph/ceph.client.admin.keyring", "Path to CephX admin keyring")
	minOSDs := flags.Int("min-osds", -1, "Minimum up+in OSDs required before readiness passes (-1 = auto)")
	hostBatchSize := flags.Int("host-batch-size", 25, "Number of HostSpecs submitted per orch apply batch")
	waitTimeout := flags.Duration("timeout", 15*time.Minute, "Maximum time to wait for cluster and service readiness")
	stateDir := flags.String("state-dir", runstate.DefaultRoot, "Root directory for run state")
	foreground := flags.Bool("foreground", false, "Run inline in this terminal instead of detaching")
	logLevelFlag := flags.String("log-level", "info", "Log verbosity: debug, info, warn, error")
	logFormatFlag := flags.String("log-format", "text", "Log output format: text or json")
	verbose := flags.Bool("verbose", false, "Shorthand for --log-level debug")
	flags.BoolVar(verbose, "v", false, "Shorthand for --log-level debug")

	if err := flags.Parse(args); err != nil {
		return err
	}
	if len(manifestPaths) == 0 {
		return fmt.Errorf("missing required flag: -f <manifest.yaml|dir> (repeatable)")
	}

	logLevel, err := parseLogLevel(*logLevelFlag)
	if err != nil {
		return err
	}
	if *verbose {
		logLevel = slog.LevelDebug
	}
	logFormat, err := parseLogFormat(*logFormatFlag)
	if err != nil {
		return err
	}

	// --- Foreground pre-flight (fast, synchronous) ---

	// Validate an explicit --fsid up front so a malformed value fails before any work.
	var explicitFSID string
	if *fsidFlag != "" {
		explicitFSID, err = manifest.ValidateUUID(*fsidFlag)
		if err != nil {
			return fmt.Errorf("invalid --fsid: %w", err)
		}
	}

	// Resolve every -f argument to an absolute path (deduplicated, order preserved) so the detached
	// worker loads the exact same set regardless of its working directory.
	absManifestPaths, err := resolveManifestPaths(manifestPaths)
	if err != nil {
		return err
	}

	parsedManifest, err := manifest.LoadManifests(absManifestPaths)
	if err != nil {
		return fmt.Errorf("manifest load failed: %w", err)
	}

	if manifestIsEmpty(parsedManifest) {
		return fmt.Errorf("manifest declares nothing to apply: no ClusterSpec, HostSpec, ServiceSpec, or logical resources")
	}

	fsid, err := resolveTargetFSID(parsedManifest, explicitFSID)
	if err != nil {
		return err
	}

	// Resolve the config/keyring for this FSID so an externally bootstrapped cluster (whose config
	// may live under /var/lib/ceph/<fsid>/config rather than /etc/ceph) connects seamlessly. An
	// explicit --config/--keyring always wins; otherwise discovery picks the right paths.
	resolvedConfigPath, resolvedKeyringPath := resolveConnectionPaths(flags, fsid, *configPath, *keyringPath)

	// Reject resource kinds no provider recognizes, and let each provider validate its own
	// resources, before detaching a worker.
	if err := resourceRegistry().Validate(parsedManifest.Resources, parsedManifest); err != nil {
		return err
	}

	if err := runstate.EnsureRoot(*stateDir); err != nil {
		return err
	}
	layout := runstate.NewLayout(*stateDir, fsid)
	if err := layout.EnsureRunDir(); err != nil {
		return err
	}

	// Acquire the per-FSID lock up front. We hand this same lock (its open file
	// description) to the worker so there is no release/re-acquire race window.
	lock, err := runstate.AcquireLock(layout.LockPath())
	if err != nil {
		if errors.Is(err, runstate.ErrLocked) {
			return fmt.Errorf("an apply run is already active for cluster %s; see `cephdecl status`", fsid)
		}
		return err
	}
	lockReleased := false
	defer func() {
		if !lockReleased {
			_ = lock.Release()
		}
	}()

	// Fresh run: truncate prior output so it does not bleed in, then write the initial
	// state and latest pointer under the lock.
	for _, path := range []string{layout.EventsPath(), layout.BootstrapLogPath(), layout.WorkerStderrPath()} {
		if err := truncateUnderLock(path); err != nil {
			return err
		}
	}

	cfg := applyConfig{
		manifestPaths: absManifestPaths,
		configPath:    resolvedConfigPath,
		keyringPath:   resolvedKeyringPath,
		stateDir:      *stateDir,
		fsid:          fsid,
		runID:         generateRunID(),
		minOSDs:       *minOSDs,
		hostBatchSize: *hostBatchSize,
		timeout:       *waitTimeout,
		logLevel:      logLevel,
		logFormat:     logFormat,
	}

	state := runstate.NewState(cfg.runID, fsid, 0, strings.Join(absManifestPaths, ", "), cfg.configPath, cfg.keyringPath,
		pipelineStages(parsedManifest), skippedStageSummaries(parsedManifest))
	if err := state.Write(layout.StatePath()); err != nil {
		return err
	}
	if err := runstate.WriteLatest(*stateDir, fsid); err != nil {
		return err
	}

	// --- Foreground mode: run inline ---
	if *foreground {
		terminalReporter := ui.New(ui.Options{Out: os.Stderr, Level: logLevel, Format: logFormat})
		recorder := runstate.NewRecorder(terminalReporter, layout, state)

		// Record the foreground PID so `status` can report it. A failure here is non-fatal:
		// the pipeline still runs and the state file was already written above; status just
		// would not show the live PID. Surface it rather than dropping it silently.
		state.PID = os.Getpid()
		if err := state.Write(layout.StatePath()); err != nil {
			terminalReporter.WarnThrottled("pid-write", "failed to persist foreground run PID: "+err.Error())
		}

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		runErr := runPipeline(ctx, recorder, cfg)
		if runErr != nil {
			recorder.Finish(runstate.StatusFailed, runErr)
			return runErr
		}
		recorder.Finish(runstate.StatusSucceeded, nil)
		return nil
	}

	// --- Background mode: detach a worker and hand it the held lock ---
	pid, err := spawnWorker(cfg, lock)
	if err != nil {
		return fmt.Errorf("failed to start background worker: %w", err)
	}
	// The worker now owns the lock via the inherited fd. Close our copy WITHOUT
	// unlocking (a LOCK_UN here would release the shared OFD and defeat the lock).
	lockReleased = true
	_ = lock.File().Close()

	printStartupSummary(cfg, layout, pid)
	return nil
}

// spawnWorker self-execs this binary in hidden worker mode, detached into its own
// session, with the lock file inherited as fd 3 and stderr captured to worker.stderr.
func spawnWorker(cfg applyConfig, lock *runstate.Lock) (int, error) {
	executable, err := os.Executable()
	if err != nil {
		return 0, err
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer devNull.Close()

	layout := runstate.NewLayout(cfg.stateDir, cfg.fsid)
	// Truncate-on-open so a crashed prior worker's stderr does not linger.
	workerStderr, err := os.OpenFile(layout.WorkerStderrPath(), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer workerStderr.Close()

	cmd := exec.Command(executable, cfg.workerArgs()...)
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = workerStderr
	cmd.ExtraFiles = []*os.File{lock.File()} // becomes fd 3 in the worker
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	// Detach: do not Wait; let the worker outlive us.
	_ = cmd.Process.Release()
	return pid, nil
}

func printStartupSummary(cfg applyConfig, layout *runstate.Layout, pid int) {
	// Startup summary is operational guidance, not machine data: send it to stderr and
	// keep stdout clean for future plan/export output.
	fmt.Fprintf(os.Stderr, "✓ manifest valid — cluster %s\n", cfg.fsid)
	fmt.Fprintf(os.Stderr, "▸ apply started in background\n")
	fmt.Fprintf(os.Stderr, "  run id   %s\n", cfg.runID)
	fmt.Fprintf(os.Stderr, "  pid      %d\n", pid)
	fmt.Fprintf(os.Stderr, "  state    %s/\n", layout.RunDir())
	fmt.Fprintf(os.Stderr, "  status   cephdecl status\n")
	fmt.Fprintf(os.Stderr, "  follow   cephdecl status --watch\n")
	fmt.Fprintf(os.Stderr, "  logs     cephdecl status --logs --follow\n")
}

func truncateUnderLock(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

func generateRunID() string {
	var randomBytes [4]byte
	_, _ = rand.Read(randomBytes[:])
	return time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(randomBytes[:])
}

// resolveManifestPaths converts each -f argument to an absolute path, deduplicating while
// preserving first-seen order, so the worker loads the identical set from any working directory.
func resolveManifestPaths(inputPaths []string) ([]string, error) {
	var resolved []string
	seen := make(map[string]bool)
	for _, inputPath := range inputPaths {
		abs, err := filepath.Abs(inputPath)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve manifest path %s: %w", inputPath, err)
		}
		abs = filepath.Clean(abs)
		if seen[abs] {
			continue
		}
		seen[abs] = true
		resolved = append(resolved, abs)
	}
	return resolved, nil
}

// manifestIsEmpty reports whether the merged manifest declares nothing actionable.
func manifestIsEmpty(parsedManifest *manifest.ParsedManifest) bool {
	return parsedManifest.ClusterSpec == nil &&
		len(parsedManifest.HostSpecs) == 0 &&
		len(parsedManifest.ServiceSpecs) == 0 &&
		len(parsedManifest.Resources) == 0
}

// resolveConnectionPaths returns the config and admin keyring paths to connect to the target FSID.
// An explicitly-set --config/--keyring always takes precedence; otherwise the unified discovery
// resolves them (preferring a matching /etc/ceph/ceph.conf, falling back to
// /var/lib/ceph/<fsid>/config), and a non-empty discovered path replaces the default.
func resolveConnectionPaths(flags *flag.FlagSet, fsid, configPath, keyringPath string) (string, string) {
	configSet, keyringSet := false, false
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "config":
			configSet = true
		case "keyring":
			keyringSet = true
		}
	})
	if configSet && keyringSet {
		return configPath, keyringPath
	}

	discoveredConfig, discoveredKeyring := discovery.ResolveConnection(fsid, discovery.Options{})
	if !configSet && discoveredConfig != "" {
		configPath = discoveredConfig
	}
	if !keyringSet && discoveredKeyring != "" {
		keyringPath = discoveredKeyring
	}
	return configPath, keyringPath
}

// resolveTargetFSID determines the FSID this apply targets, reconciling the explicit --fsid flag,
// the manifest (ClusterSpec / ClusterRef, already merged into TargetFSID), and — for a Day-2
// resource-only apply with no explicit FSID — local cluster discovery.
func resolveTargetFSID(parsedManifest *manifest.ParsedManifest, explicitFSID string) (string, error) {
	manifestFSID := parsedManifest.TargetFSID // normalized by the parser

	if explicitFSID != "" && manifestFSID != "" && explicitFSID != manifestFSID {
		return "", fmt.Errorf("conflicting cluster FSIDs: --fsid %q does not match the manifest FSID %q", explicitFSID, manifestFSID)
	}
	if explicitFSID != "" {
		return explicitFSID, nil
	}
	if manifestFSID != "" {
		return manifestFSID, nil
	}

	// No explicit FSID anywhere. A ClusterSpec always carries one (the parser requires it), so we
	// are necessarily in a Day-2 / resource-only apply. Auto-detect the local cluster.
	localFSIDs, err := discoverLocalClusterFSIDs()
	if err != nil {
		return "", fmt.Errorf("failed to discover local clusters: %w", err)
	}
	switch len(localFSIDs) {
	case 1:
		return manifest.NormalizeFSID(localFSIDs[0]), nil
	case 0:
		return "", fmt.Errorf("no local Ceph cluster found and no FSID provided; include a ClusterSpec to bootstrap a new cluster, or pass --fsid / a ClusterRef to target an existing one")
	default:
		return "", fmt.Errorf("multiple local Ceph clusters found (%s); pass --fsid <uuid> or include a ClusterRef document to choose one", strings.Join(localFSIDs, ", "))
	}
}
