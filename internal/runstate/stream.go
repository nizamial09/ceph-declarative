package runstate

import (
	"fmt"
	"io"
	"os"
)

// teeWriter is the io.Writer handed to CommandRunner.RunHostCommandStreaming for
// cephadm. It writes every raw byte to bootstrap.log verbatim (so the on-disk log is a
// faithful transcript, including the dashboard password at 0600), while separately
// splitting the stream into logical lines, filtering noise, scrubbing secrets, and
// recording the meaningful lines into events.jsonl, the active stage summary, and the
// inner reporter.
type teeWriter struct {
	recorder *Recorder
	source   string
	stream   string
	inner    io.Writer // inner reporter's stream writer (filtered lines forwarded here)

	buf      []byte
	lastLine string // for consecutive-duplicate suppression
}

func (r *Recorder) newTee(source, stream string, inner io.Writer) *teeWriter {
	return &teeWriter{recorder: r, source: source, stream: stream, inner: inner}
}

func (t *teeWriter) Write(payload []byte) (int, error) {
	// 1) Raw, verbatim, to bootstrap.log (never filtered or scrubbed).
	t.recorder.mu.Lock()
	if t.recorder.bootstrapLog == nil {
		file, err := os.OpenFile(t.recorder.layout.BootstrapLogPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, filePerm)
		if err == nil {
			t.recorder.bootstrapLog = file
		}
	}
	if t.recorder.bootstrapLog != nil {
		_, _ = t.recorder.bootstrapLog.Write(payload)
	}
	t.recorder.mu.Unlock()

	// 2) Filtered, line-oriented, to events/summary/inner.
	t.buf = append(t.buf, payload...)
	lines, remainder := splitLogicalLines(t.buf)
	t.buf = remainder
	for _, raw := range lines {
		t.record(raw)
	}
	return len(payload), nil
}

// Close flushes any trailing partial line.
func (t *teeWriter) Close() error {
	if len(t.buf) > 0 {
		t.record(string(t.buf))
		t.buf = nil
	}
	return nil
}

func (t *teeWriter) record(raw string) {
	clean, ok := cleanCephadmLine(raw)
	if !ok {
		return
	}
	if clean == t.lastLine {
		return // suppress consecutive duplicates (spinner/progress residue)
	}
	t.lastLine = clean

	t.recorder.mu.Lock()
	t.recorder.updateSummaryLocked(clean)
	t.recorder.appendLocked(Event{
		Level:   "info",
		Stage:   t.recorder.current,
		Source:  t.source,
		Stream:  t.stream,
		Message: clean,
	})
	t.recorder.mu.Unlock()

	if t.inner != nil {
		fmt.Fprintln(t.inner, clean)
	}
}
