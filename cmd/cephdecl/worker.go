package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/runstate"
	"github.com/nizamial09/ceph-declarative/internal/ui"
)

// lockInheritedFD is the fixed descriptor the parent passes the held apply lock on via
// exec.Cmd.ExtraFiles (the first extra file lands at fd 3).
const lockInheritedFD = 3

// runWorker is the hidden detached mode that actually executes the pipeline. Its stderr
// is already pointed at <run-dir>/worker.stderr by the parent, so CGO/librados aborts
// and Go panics are captured there.
func runWorker(args []string) error {
	flags := flag.NewFlagSet(workerSubcommand, flag.ContinueOnError)
	fsid := flags.String("fsid", "", "")
	runID := flags.String("run-id", "", "")
	var manifestPaths repeatedPaths
	flags.Var(&manifestPaths, "f", "")
	configPath := flags.String("config", "", "")
	keyringPath := flags.String("keyring", "", "")
	minOSDs := flags.Int("min-osds", -1, "")
	hostBatchSize := flags.Int("host-batch-size", 25, "")
	waitTimeout := flags.Duration("timeout", 15*time.Minute, "")
	stateDir := flags.String("state-dir", runstate.DefaultRoot, "")
	if err := flags.Parse(args); err != nil {
		return err
	}

	// Adopt the inherited lock and keep the *os.File reachable for the whole process so
	// the GC finalizer never closes the fd and drops the lock early.
	layout := runstate.NewLayout(*stateDir, *fsid)
	lock := runstate.NewLockFromFD(lockInheritedFD, layout.LockPath())
	defer lock.Release()

	state, err := runstate.LoadState(layout.StatePath())
	if err != nil {
		return fmt.Errorf("worker could not load run state: %w", err)
	}
	state.PID = os.Getpid()

	cfg := applyConfig{
		manifestPaths: manifestPaths,
		configPath:    *configPath,
		keyringPath:   *keyringPath,
		stateDir:      *stateDir,
		fsid:          *fsid,
		runID:         *runID,
		minOSDs:       *minOSDs,
		hostBatchSize: *hostBatchSize,
		timeout:       *waitTimeout,
	}

	// Detached: nothing watches our stderr-as-terminal, so render to Discard; all
	// visibility comes from the state/event files that `cephdecl status` reads.
	recorder := runstate.NewRecorder(ui.Discard(), layout, state)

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
