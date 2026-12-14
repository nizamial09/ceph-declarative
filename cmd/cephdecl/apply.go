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
	"syscall"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/resources"
	"github.com/nizamial09/ceph-declarative/internal/runstate"
	"github.com/nizamial09/ceph-declarative/internal/ui"
)

// applyConfig is the resolved set of inputs shared by the foreground path and the
// detached worker. It holds only paths and scalars — never secret values.
type applyConfig struct {
	manifestPath  string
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
// here: the manifest file (which may carry passwords) is referenced by path only.
func (c applyConfig) workerArgs() []string {
	return []string{
		workerSubcommand,
		"--fsid", c.fsid,
		"--run-id", c.runID,
		"-f", c.manifestPath,
		"--config", c.configPath,
		"--keyring", c.keyringPath,
		"--min-osds", strconv.Itoa(c.minOSDs),
		"--host-batch-size", strconv.Itoa(c.hostBatchSize),
		"--timeout", c.timeout.String(),
		"--state-dir", c.stateDir,
	}
}

const workerSubcommand = "__worker"

func runApply(args []string) error {
	flags := flag.NewFlagSet("apply", flag.ContinueOnError)
	manifestPath := flags.String("f", "", "Path to a manifest YAML file or directory")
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
	if *manifestPath == "" {
		return fmt.Errorf("missing required flag: -f <manifest.yaml>")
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

	absManifest, err := filepath.Abs(*manifestPath)
	if err != nil {
		return fmt.Errorf("failed to resolve manifest path: %w", err)
	}
	parsedManifest, err := manifest.LoadManifest(absManifest)
	if err != nil {
		return fmt.Errorf("manifest load failed: %w", err)
	}
	fsid := parsedManifest.TargetFSID
	if fsid == "" {
		return fmt.Errorf("manifest has no resolvable cluster FSID (set spec.fsid in a ClusterSpec); it is required for run tracking")
	}

	// Reject resource kinds no provider recognizes, and let each provider validate its own
	// resources, before detaching a worker.
	if err := resources.DefaultRegistry().Validate(parsedManifest.Resources, parsedManifest); err != nil {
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
		manifestPath:  absManifest,
		configPath:    *configPath,
		keyringPath:   *keyringPath,
		stateDir:      *stateDir,
		fsid:          fsid,
		runID:         generateRunID(),
		minOSDs:       *minOSDs,
		hostBatchSize: *hostBatchSize,
		timeout:       *waitTimeout,
		logLevel:      logLevel,
		logFormat:     logFormat,
	}

	state := runstate.NewState(cfg.runID, fsid, 0, absManifest, cfg.configPath, cfg.keyringPath,
		pipelineStages(parsedManifest), skippedStageSummaries(parsedManifest))
	if err := state.Write(layout.StatePath()); err != nil {
		return err
	}
	if err := runstate.WriteLatest(*stateDir, fsid); err != nil {
		return err
	}

	// --- Foreground mode: run inline ---
	if *foreground {
		state.PID = os.Getpid()
		_ = state.Write(layout.StatePath())

		terminalReporter := ui.New(ui.Options{Out: os.Stderr, Level: logLevel, Format: logFormat})
		recorder := runstate.NewRecorder(terminalReporter, layout, state)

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
