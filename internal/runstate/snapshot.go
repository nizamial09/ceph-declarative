package runstate

import (
	"os"
	"strings"
)

// Snapshot is the read-side view assembled for `cephdecl status`: the persisted state,
// worker liveness derived from the lock, and recent events.
type Snapshot struct {
	Layout      *Layout
	State       *State
	WorkerAlive bool   // the apply lock is currently held
	Crashed     bool   // state says running but no worker holds the lock
	CrashTail   string // tail of worker.stderr when crashed and non-empty
	Events      []Event
}

// LoadSnapshot reads the state, events, and lock status for a cluster. It returns an
// error only if state.json cannot be read; a missing lock or events file degrades
// gracefully.
func LoadSnapshot(layout *Layout, eventsN int) (*Snapshot, error) {
	state, err := LoadState(layout.StatePath())
	if err != nil {
		return nil, err
	}

	locked, lockErr := IsLocked(layout.LockPath())
	alive := lockErr == nil && locked

	snapshot := &Snapshot{
		Layout:      layout,
		State:       state,
		WorkerAlive: alive,
	}

	// A run marked running whose lock nobody holds means the worker died without
	// recording a terminal status.
	if state.Status == StatusRunning && lockErr == nil && !locked {
		snapshot.Crashed = true
		snapshot.CrashTail = readWorkerStderrTail(layout.WorkerStderrPath(), 20)
	}

	events, err := TailEvents(layout.EventsPath(), eventsN)
	if err == nil {
		snapshot.Events = events
	}

	return snapshot, nil
}

// EffectiveStatus returns the status to display, accounting for crash detection.
func (s *Snapshot) EffectiveStatus() RunStatus {
	if s.Crashed {
		return StatusFailed
	}
	return s.State.Status
}

// readWorkerStderrTail returns up to the last maxLines non-empty lines of the worker's
// stderr capture, or "" if the file is empty or unreadable.
func readWorkerStderrTail(path string, maxLines int) string {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}
