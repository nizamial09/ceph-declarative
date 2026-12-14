package runstate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// RunStatus is the overall status of a run.
type RunStatus string

const (
	StatusRunning   RunStatus = "running"
	StatusSucceeded RunStatus = "succeeded"
	StatusFailed    RunStatus = "failed"
)

// StageStatus is the status of a single pipeline stage.
type StageStatus string

const (
	StagePending StageStatus = "pending"
	StageRunning StageStatus = "running"
	StageDone    StageStatus = "done"
	StageSkipped StageStatus = "skipped"
	StageFailed  StageStatus = "failed"
)

// Stage is one ordered step of the apply pipeline.
type Stage struct {
	Name      string      `json:"name"`
	Status    StageStatus `json:"status"`
	StartedAt *time.Time  `json:"started_at,omitempty"`
	ElapsedMS int64       `json:"elapsed_ms"`
	Summary   string      `json:"summary,omitempty"`
}

// State is the atomically-persisted snapshot of a run. It stores only paths, never
// secret values.
type State struct {
	RunID        string    `json:"run_id"`
	FSID         string    `json:"fsid"`
	PID          int       `json:"pid"`
	ManifestPath string    `json:"manifest_path"`
	ConfigPath   string    `json:"config_path,omitempty"`
	KeyringPath  string    `json:"keyring_path,omitempty"`
	Status       RunStatus `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	Error        string    `json:"error,omitempty"`
	Stages       []Stage   `json:"stages"`
}

// NewState builds an initial running State with the given ordered stage names, all pending.
// skippedSummaries pre-marks the named stages as skipped and records a concise summary for
// each (e.g. "apply" with "no hosts or services declared"), so the status SUMMARY column is
// never blank for a stage that will not run.
func NewState(runID, fsid string, pid int, manifestPath, configPath, keyringPath string, stageNames []string, skippedSummaries map[string]string) *State {
	now := time.Now().UTC()
	stages := make([]Stage, 0, len(stageNames))
	for _, name := range stageNames {
		stage := Stage{Name: name, Status: StagePending}
		if summary, skip := skippedSummaries[name]; skip {
			stage.Status = StageSkipped
			stage.Summary = summary
		}
		stages = append(stages, stage)
	}
	return &State{
		RunID:        runID,
		FSID:         fsid,
		PID:          pid,
		ManifestPath: manifestPath,
		ConfigPath:   configPath,
		KeyringPath:  keyringPath,
		Status:       StatusRunning,
		CreatedAt:    now,
		UpdatedAt:    now,
		Stages:       stages,
	}
}

// Stage returns a pointer to the named stage, or nil if absent.
func (s *State) Stage(name string) *Stage {
	for i := range s.Stages {
		if s.Stages[i].Name == name {
			return &s.Stages[i]
		}
	}
	return nil
}

// Write atomically persists the state to path (temp write + fsync + rename).
func (s *State) Write(path string) error {
	s.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data, filePerm)
}

// LoadState reads and parses a state.json file.
func LoadState(path string) (*State, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("failed to parse state %q: %w", path, err)
	}
	return &state, nil
}

// writeFileAtomic writes data to a temp file in the same directory, fsyncs it, and
// renames it over path so readers never observe a partial file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file in %q: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op after a successful rename

	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
