package ui

import (
	"io"
	"log/slog"
	"sync"
)

// RecordedEvent captures one reporter call for assertions in unit tests.
type RecordedEvent struct {
	Kind  string // "stage", "done", "fail", "event", "warn", "progress", "warn_throttled"
	Stage string
	Msg   string
	Attrs []slog.Attr
}

// Recorder is a Reporter that records calls instead of writing anywhere. It lets
// packages assert what they reported without scraping stdout/stderr.
type Recorder struct {
	mu     sync.Mutex
	events []RecordedEvent
}

// NewRecorder returns an empty Recorder.
func NewRecorder() *Recorder { return &Recorder{} }

// Events returns a copy of the recorded events.
func (rec *Recorder) Events() []RecordedEvent {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]RecordedEvent(nil), rec.events...)
}

// Count returns how many recorded events have the given kind.
func (rec *Recorder) Count(kind string) int {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	total := 0
	for _, event := range rec.events {
		if event.Kind == kind {
			total++
		}
	}
	return total
}

func (rec *Recorder) add(event RecordedEvent) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.events = append(rec.events, event)
}

func (rec *Recorder) Stage(name, startMsg string) StageHandle {
	rec.add(RecordedEvent{Kind: "stage", Stage: name, Msg: startMsg})
	return &recorderStage{recorder: rec, name: name}
}

func (rec *Recorder) Event(msg string, attrs ...slog.Attr) {
	rec.add(RecordedEvent{Kind: "event", Msg: msg, Attrs: attrs})
}

func (rec *Recorder) Warn(msg string, attrs ...slog.Attr) {
	rec.add(RecordedEvent{Kind: "warn", Msg: msg, Attrs: attrs})
}

func (rec *Recorder) Progress(key, msg string, attrs ...slog.Attr) {
	rec.add(RecordedEvent{Kind: "progress", Stage: key, Msg: msg, Attrs: attrs})
}

func (rec *Recorder) WarnThrottled(key, msg string, attrs ...slog.Attr) {
	rec.add(RecordedEvent{Kind: "warn_throttled", Stage: key, Msg: msg, Attrs: attrs})
}

func (rec *Recorder) StreamWriters(string) (io.Writer, io.Writer) {
	return io.Discard, io.Discard
}

type recorderStage struct {
	recorder *Recorder
	name     string
}

func (s *recorderStage) Done(msg string, attrs ...slog.Attr) {
	s.recorder.add(RecordedEvent{Kind: "done", Stage: s.name, Msg: msg, Attrs: attrs})
}

func (s *recorderStage) Fail(err error) {
	s.recorder.add(RecordedEvent{Kind: "fail", Stage: s.name, Msg: err.Error()})
}
