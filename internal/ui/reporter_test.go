package ui

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// fakeClock lets tests drive the reporter's heartbeat deterministically.
type fakeClock struct{ now time.Time }

func (c *fakeClock) advance(d time.Duration) { c.now = c.now.Add(d) }
func (c *fakeClock) time() time.Time         { return c.now }

func newTestReporter(t *testing.T, opts Options) (*reporter, *bytes.Buffer, *fakeClock) {
	t.Helper()
	buf := &bytes.Buffer{}
	opts.Out = buf
	if opts.Interactive == nil {
		interactive := false
		opts.Interactive = &interactive
	}
	rep, ok := New(opts).(*reporter)
	if !ok {
		t.Fatalf("expected *reporter, got %T", rep)
	}
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0).UTC()}
	rep.now = clock.time
	return rep, buf, clock
}

func TestReporterWritesToConfiguredWriterNotStdout(t *testing.T) {
	rep, buf, _ := newTestReporter(t, Options{})
	rep.Event("hello")
	if !strings.Contains(buf.String(), "hello") {
		t.Fatalf("expected event in configured writer, got %q", buf.String())
	}
}

func TestReporterLevelFiltering(t *testing.T) {
	rep, buf, _ := newTestReporter(t, Options{Level: slog.LevelWarn})
	rep.Event("quiet info")
	if buf.Len() != 0 {
		t.Fatalf("info should be filtered at warn level, got %q", buf.String())
	}
	rep.WarnThrottled("warn-key", "loud warning")
	if !strings.Contains(buf.String(), "loud warning") {
		t.Fatalf("warn should pass warn-level filter, got %q", buf.String())
	}
}

func TestProgressThrottleNonInteractive(t *testing.T) {
	rep, buf, clock := newTestReporter(t, Options{HeartbeatInterval: 30 * time.Second})

	rep.Progress("readiness", "osds=0/1") // state change -> emit
	rep.Progress("readiness", "osds=0/1") // unchanged, within window -> suppressed
	clock.advance(5 * time.Second)
	rep.Progress("readiness", "osds=0/1") // still within heartbeat window -> suppressed

	if got := strings.Count(buf.String(), "osds=0/1"); got != 1 {
		t.Fatalf("expected 1 emitted line before heartbeat, got %d in %q", got, buf.String())
	}

	clock.advance(30 * time.Second) // cross the heartbeat interval
	rep.Progress("readiness", "osds=0/1")
	if got := strings.Count(buf.String(), "osds=0/1"); got != 2 {
		t.Fatalf("expected heartbeat re-emit, got %d lines in %q", got, buf.String())
	}
	if !strings.Contains(buf.String(), "repeat=") {
		t.Fatalf("expected heartbeat to carry a repeat count, got %q", buf.String())
	}

	rep.Progress("readiness", "osds=1/1") // changed -> immediate emit
	if !strings.Contains(buf.String(), "osds=1/1") {
		t.Fatalf("expected changed state to emit immediately, got %q", buf.String())
	}
}

func TestProgressInteractiveRedrawsInPlace(t *testing.T) {
	interactive := true
	rep, buf, _ := newTestReporter(t, Options{Interactive: &interactive})
	rep.Progress("readiness", "osds=0/1")
	rep.Progress("readiness", "osds=0/1")
	out := buf.String()
	if strings.Count(out, "\r") != 2 {
		t.Fatalf("expected two in-place redraws (carriage returns), got %q", out)
	}
	if strings.Contains(out, "\n") {
		t.Fatalf("in-place progress should not emit newlines until a later line, got %q", out)
	}
}

func TestWarnThrottledEmitsOnTextChange(t *testing.T) {
	rep, buf, _ := newTestReporter(t, Options{HeartbeatInterval: time.Hour})
	rep.WarnThrottled("readiness-error", "mgr busy")
	rep.WarnThrottled("readiness-error", "mgr busy")        // identical -> suppressed
	rep.WarnThrottled("readiness-error", "connection lost") // changed -> emit
	if got := strings.Count(buf.String(), "mgr busy"); got != 1 {
		t.Fatalf("expected identical warnings throttled to 1, got %d", got)
	}
	if !strings.Contains(buf.String(), "connection lost") {
		t.Fatalf("expected changed warning text to emit, got %q", buf.String())
	}
}

func TestJSONFormatProducesParseableLines(t *testing.T) {
	rep, buf, _ := newTestReporter(t, Options{Format: FormatJSON})
	stage := rep.Stage("manifest", "loading")
	stage.Done("parsed", slog.Int("hosts", 3))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 json lines, got %d: %q", len(lines), buf.String())
	}
	var done map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &done); err != nil {
		t.Fatalf("done line is not valid json: %v (%q)", err, lines[1])
	}
	if done["stage"] != "manifest" || done["msg"] != "parsed" {
		t.Fatalf("unexpected json fields: %v", done)
	}
	if _, ok := done["hosts"]; !ok {
		t.Fatalf("expected hosts attr in json output: %v", done)
	}
	if _, ok := done["elapsed_ms"]; !ok {
		t.Fatalf("expected duration rendered as elapsed_ms in json output: %v", done)
	}
	if _, ok := done["elapsed"]; ok {
		t.Fatalf("raw nanosecond duration should not appear in json output: %v", done)
	}
}

func TestStreamWritersSplitLinesWithoutScannerCap(t *testing.T) {
	rep, buf, _ := newTestReporter(t, Options{})
	stdoutW, _ := rep.StreamWriters("cephadm")

	// A single line well over the 64KB bufio.Scanner default, delivered in chunks.
	long := strings.Repeat("x", 100_000)
	io.WriteString(stdoutW, long[:40_000])
	io.WriteString(stdoutW, long[40_000:])
	io.WriteString(stdoutW, "\ntail-without-newline")
	if closer, ok := stdoutW.(io.Closer); ok {
		closer.Close()
	}

	out := buf.String()
	if !strings.Contains(out, long) {
		t.Fatal("expected the full long line to be emitted intact")
	}
	if !strings.Contains(out, "tail-without-newline") {
		t.Fatal("expected trailing partial line to be flushed on Close")
	}
	if !strings.Contains(out, "source=cephadm") || !strings.Contains(out, "stream=stdout") {
		t.Fatalf("expected source/stream attrs on streamed lines, got %q", out)
	}
}

func TestPendingNewlineFlushedBeforeNextLine(t *testing.T) {
	interactive := true
	rep, buf, _ := newTestReporter(t, Options{Interactive: &interactive})
	rep.Progress("readiness", "waiting")
	rep.Event("done waiting")
	out := buf.String()
	// The in-place progress line must be terminated by a newline before "done waiting".
	idx := strings.Index(out, "done waiting")
	if idx < 0 || !strings.Contains(out[:idx], "\n") {
		t.Fatalf("expected newline flushed before next line, got %q", out)
	}
}
