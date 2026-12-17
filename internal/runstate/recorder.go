package runstate

import (
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/ui"
)

// Recorder is a ui.Reporter decorator that persists run state and events while
// forwarding to an inner reporter (a terminal reporter in foreground, ui.Discard in a
// detached worker). Because it satisfies ui.Reporter, internal/bootstrap,
// internal/orchestrator, and internal/preconditions stay fully decoupled from
// runstate — they only ever see the interface.
//
// The extra control methods (SkipStage, Finish) are used only by the command/worker
// layer, which is allowed to know about runstate.
type Recorder struct {
	inner  ui.Reporter
	layout *Layout
	state  *State

	mu           sync.Mutex
	current      string            // name of the stage currently running
	progressSeen map[string]string // dedup key -> last message
	bootstrapLog *os.File          // lazily opened on first StreamWriters call
}

// NewRecorder wraps inner and will persist to the files described by layout, starting
// from the given state. A nil inner is treated as ui.Discard.
func NewRecorder(inner ui.Reporter, layout *Layout, state *State) *Recorder {
	if inner == nil {
		inner = ui.Discard()
	}
	return &Recorder{
		inner:        inner,
		layout:       layout,
		state:        state,
		progressSeen: make(map[string]string),
	}
}

var _ ui.Reporter = (*Recorder)(nil)

// --- ui.Reporter implementation ---

func (r *Recorder) Stage(name, startMsg string) ui.StageHandle {
	r.mu.Lock()
	r.current = name
	if stage := r.state.Stage(name); stage != nil {
		now := time.Now().UTC()
		stage.Status = StageRunning
		stage.StartedAt = &now
		stage.Summary = scrubMessage(startMsg)
	}
	r.persistLocked()
	r.appendLocked(Event{Level: "info", Stage: name, Message: startMsg})
	r.mu.Unlock()

	return &recorderStage{recorder: r, name: name, inner: r.inner.Stage(name, startMsg)}
}

func (r *Recorder) Event(msg string, attrs ...slog.Attr) {
	r.mu.Lock()
	r.updateSummaryLocked(msg)
	r.appendLocked(Event{Level: "info", Stage: r.current, Message: msg, Attrs: attrsToMap(attrs)})
	r.mu.Unlock()
	r.inner.Event(msg, attrs...)
}

func (r *Recorder) Warn(msg string, attrs ...slog.Attr) {
	r.mu.Lock()
	r.appendLocked(Event{Level: "warn", Stage: r.current, Message: msg, Attrs: attrsToMap(attrs)})
	r.mu.Unlock()
	r.inner.Warn(msg, attrs...)
}

func (r *Recorder) Progress(key, msg string, attrs ...slog.Attr) {
	r.mu.Lock()
	r.updateSummaryLocked(msg)
	// The summary in state.json always reflects the latest poll; the events feed only
	// records changes so it does not fill with identical readiness lines.
	if r.progressSeen[key] != msg {
		r.progressSeen[key] = msg
		r.appendLocked(Event{Level: "info", Stage: r.current, Message: msg, Attrs: attrsToMap(attrs)})
	} else {
		r.persistLocked()
	}
	r.mu.Unlock()
	r.inner.Progress(key, msg, attrs...)
}

func (r *Recorder) WarnThrottled(key, msg string, attrs ...slog.Attr) {
	r.mu.Lock()
	if r.progressSeen[key] != msg {
		r.progressSeen[key] = msg
		r.appendLocked(Event{Level: "warn", Stage: r.current, Message: msg, Attrs: attrsToMap(attrs)})
	}
	r.mu.Unlock()
	r.inner.WarnThrottled(key, msg, attrs...)
}

func (r *Recorder) StreamWriters(source string) (io.Writer, io.Writer) {
	innerOut, innerErr := r.inner.StreamWriters(source)
	return r.newTee(source, "stdout", innerOut), r.newTee(source, "stderr", innerErr)
}

// --- worker/command-only control methods ---

// SkipStage marks a stage skipped with a concise, human-readable summary (e.g. apply when
// there are no specs), so the status SUMMARY column is never blank. The summary is recorded
// whether the stage was pending or already pre-marked skipped in the initial state.
func (r *Recorder) SkipStage(name, summary string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if stage := r.state.Stage(name); stage != nil && (stage.Status == StagePending || stage.Status == StageSkipped) {
		stage.Status = StageSkipped
		if summary != "" {
			stage.Summary = scrubMessage(summary)
		}
	}
	r.persistLocked()
}

// Finish records the terminal run status and closes the bootstrap log. On failure the
// error message is stored and any still-running stage is marked failed.
func (r *Recorder) Finish(status RunStatus, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.state.Status = status
	if err != nil {
		r.state.Error = scrubErrorMessage(err)
		for i := range r.state.Stages {
			if r.state.Stages[i].Status == StageRunning {
				r.state.Stages[i].Status = StageFailed
			}
		}
	}
	r.persistLocked()
	r.appendLocked(Event{Level: levelForStatus(status), Stage: r.current, Message: "run " + string(status)})

	if r.bootstrapLog != nil {
		_ = r.bootstrapLog.Close()
		r.bootstrapLog = nil
	}
}

// --- internal helpers (caller must hold r.mu) ---

func (r *Recorder) updateSummaryLocked(msg string) {
	if stage := r.state.Stage(r.current); stage != nil {
		stage.Summary = scrubMessage(msg)
		if stage.StartedAt != nil {
			stage.ElapsedMS = time.Since(*stage.StartedAt).Milliseconds()
		}
	}
}

func (r *Recorder) persistLocked() {
	// Best-effort: a transient write failure must not crash the pipeline. The next
	// update will try again.
	_ = r.state.Write(r.layout.StatePath())
}

// appendLocked scrubs the event's message and string-valued attributes, then writes it to the
// event feed. Centralizing the scrub here guarantees every reporter path (Stage/Event/Warn/
// Progress/WarnThrottled/Done/Fail/Finish) persists only redacted, ANSI-free text.
func (r *Recorder) appendLocked(event Event) {
	event.Message = scrubMessage(event.Message)
	event.Attrs = scrubAttrs(event.Attrs)
	_ = appendEvent(r.layout.EventsPath(), event)
}

type recorderStage struct {
	recorder *Recorder
	name     string
	inner    ui.StageHandle
}

func (s *recorderStage) Done(msg string, attrs ...slog.Attr) {
	s.recorder.mu.Lock()
	if stage := s.recorder.state.Stage(s.name); stage != nil {
		stage.Status = StageDone
		stage.Summary = scrubMessage(msg)
		if stage.StartedAt != nil {
			stage.ElapsedMS = time.Since(*stage.StartedAt).Milliseconds()
		}
	}
	s.recorder.persistLocked()
	s.recorder.appendLocked(Event{Level: "info", Stage: s.name, Message: msg, Attrs: attrsToMap(attrs)})
	s.recorder.mu.Unlock()
	s.inner.Done(msg, attrs...)
}

func (s *recorderStage) Fail(err error) {
	s.recorder.mu.Lock()
	if stage := s.recorder.state.Stage(s.name); stage != nil {
		stage.Status = StageFailed
		stage.Summary = scrubErrorMessage(err)
		if stage.StartedAt != nil {
			stage.ElapsedMS = time.Since(*stage.StartedAt).Milliseconds()
		}
	}
	s.recorder.state.Error = scrubErrorMessage(err)
	s.recorder.persistLocked()
	s.recorder.appendLocked(Event{Level: "error", Stage: s.name, Message: err.Error()})
	s.recorder.mu.Unlock()
	s.inner.Fail(err)
}

// scrubMessage strips terminal control bytes and redacts credential-looking values from any
// text before it is persisted to state.json or events.jsonl.
func scrubMessage(text string) string {
	return scrubSecrets(stripANSI(text))
}

// scrubErrorMessage renders err as a scrubbed string ("" for a nil error).
func scrubErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	return scrubMessage(err.Error())
}

// scrubAttrs redacts event attributes in place: an attribute whose KEY names a credential (e.g.
// "dashboard_password", "secret_key") has its value fully redacted regardless of type, and any
// string value is additionally scrubbed for embedded secrets.
func scrubAttrs(attrs map[string]any) map[string]any {
	for key, value := range attrs {
		if secretKeyName(key) {
			attrs[key] = redaction
			continue
		}
		if text, ok := value.(string); ok {
			attrs[key] = scrubMessage(text)
		}
	}
	return attrs
}

func attrsToMap(attrs []slog.Attr) map[string]any {
	if len(attrs) == 0 {
		return nil
	}
	out := make(map[string]any, len(attrs))
	for _, attr := range attrs {
		if attr.Equal(slog.Attr{}) {
			continue
		}
		if attr.Value.Kind() == slog.KindDuration {
			out[attr.Key+"_ms"] = attr.Value.Duration().Milliseconds()
			continue
		}
		out[attr.Key] = attr.Value.Any()
	}
	return out
}

func levelForStatus(status RunStatus) string {
	if status == StatusFailed {
		return "error"
	}
	return "info"
}
