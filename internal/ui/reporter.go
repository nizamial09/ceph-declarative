// Package ui is the output boundary for cephdecl. Every package reports progress
// through a Reporter instead of calling fmt.Print* or touching os.Stdout/os.Stderr
// directly, so that internal packages stay quiet (and assertable) in unit tests and
// all human/log output is funnelled to a single configurable writer (stderr).
//
// stdout is deliberately left untouched here: it is reserved for future machine
// payloads (plan/export/JSON data). Reporter writes only to its configured Out,
// which cmd/cephdecl points at os.Stderr.
package ui

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// Format selects how reporter output is rendered.
type Format string

const (
	FormatText Format = "text"
	FormatJSON Format = "json"
)

// DefaultHeartbeatInterval bounds how often an unchanged throttled line (readiness
// polling, repeated transient errors) is re-emitted in non-interactive output, so a
// multi-hour deployment does not spam thousands of identical lines.
const DefaultHeartbeatInterval = 30 * time.Second

// Glyphs used in text mode. Kept ASCII-friendly with a couple of marks.
const (
	glyphStageStart = "▸"
	glyphDone       = "✓"
	glyphFail       = "✗"
	glyphEvent      = "•"
	glyphProgress   = "…"
	glyphWarn       = "!"
	glyphStream     = "│"
)

// Reporter is the sink every package uses instead of printing directly.
type Reporter interface {
	// Stage begins a named stage and returns a handle to finish it. The handle
	// records elapsed time so stages self-report their duration without hardcoded
	// counters like "[1/5]".
	Stage(name, startMsg string) StageHandle
	// Event logs an info-level sub-step (e.g. one batch applied).
	Event(msg string, attrs ...slog.Attr)
	// Warn logs a warning immediately.
	Warn(msg string, attrs ...slog.Attr)
	// Progress logs a high-frequency info line keyed by key. In an interactive TTY
	// it redraws in place; otherwise it emits only on change plus a heartbeat.
	Progress(key, msg string, attrs ...slog.Attr)
	// WarnThrottled behaves like Progress but at warn level: it emits on first
	// occurrence and whenever the text changes, and throttles identical repeats to
	// the heartbeat interval with a repeat count.
	WarnThrottled(key, msg string, attrs ...slog.Attr)
	// StreamWriters returns line-splitting writers that turn each line of a child
	// process's output into a structured event tagged with source and stream. The
	// returned writers implement io.Closer; Close flushes any trailing partial line.
	StreamWriters(source string) (stdout io.Writer, stderr io.Writer)
}

// StageHandle finishes a stage started via Reporter.Stage.
type StageHandle interface {
	Done(msg string, attrs ...slog.Attr)
	Fail(err error)
}

// Options configures a Reporter. The zero value is usable: it writes info-level
// text to os.Stderr with auto-detected interactivity and color.
type Options struct {
	Out               io.Writer     // default os.Stderr
	Level             slog.Level    // default LevelInfo
	Format            Format        // default FormatText
	Interactive       *bool         // nil => auto-detect from Out being a TTY
	Color             *bool         // nil => auto (interactive && NO_COLOR unset)
	HeartbeatInterval time.Duration // default DefaultHeartbeatInterval
}

type reporter struct {
	mu          sync.Mutex
	out         io.Writer
	level       slog.Level
	format      Format
	interactive bool
	color       bool
	heartbeat   time.Duration
	now         func() time.Time

	jsonLogger *slog.Logger // non-nil only when format == FormatJSON

	pendingNewline bool // a text in-place line is open and needs a newline before the next line
	progress       map[string]*progressState
}

type progressState struct {
	lastMsg    string
	lastEmit   time.Time
	suppressed int
}

// New builds a Reporter from Options.
func New(opts Options) Reporter {
	out := opts.Out
	if out == nil {
		out = os.Stderr
	}

	format := opts.Format
	if format == "" {
		format = FormatText
	}

	interactive := false
	if opts.Interactive != nil {
		interactive = *opts.Interactive
	} else if file, ok := out.(*os.File); ok {
		interactive = term.IsTerminal(int(file.Fd()))
	}

	color := interactive && os.Getenv("NO_COLOR") == ""
	if opts.Color != nil {
		color = *opts.Color
	}

	heartbeat := opts.HeartbeatInterval
	if heartbeat <= 0 {
		heartbeat = DefaultHeartbeatInterval
	}

	r := &reporter{
		out:         out,
		level:       opts.Level,
		format:      format,
		interactive: interactive,
		color:       color,
		heartbeat:   heartbeat,
		now:         time.Now,
		progress:    make(map[string]*progressState),
	}

	if format == FormatJSON {
		r.jsonLogger = slog.New(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: opts.Level}))
	}

	return r
}

// Discard returns a Reporter that drops everything. Used as the safe default when
// no reporter is injected (keeps unit tests silent).
func Discard() Reporter { return discardReporter{} }

func (r *reporter) Stage(name, startMsg string) StageHandle {
	r.log(slog.LevelInfo, glyphStageStart, name, startMsg, nil)
	return &stageHandle{reporter: r, name: name, start: r.now()}
}

func (r *reporter) Event(msg string, attrs ...slog.Attr) {
	r.log(slog.LevelInfo, glyphEvent, "", msg, attrs)
}

func (r *reporter) Warn(msg string, attrs ...slog.Attr) {
	r.log(slog.LevelWarn, glyphWarn, "", msg, attrs)
}

func (r *reporter) Progress(key, msg string, attrs ...slog.Attr) {
	r.throttled(slog.LevelInfo, glyphProgress, key, msg, attrs)
}

func (r *reporter) WarnThrottled(key, msg string, attrs ...slog.Attr) {
	r.throttled(slog.LevelWarn, glyphWarn, key, msg, attrs)
}

func (r *reporter) StreamWriters(source string) (io.Writer, io.Writer) {
	return r.newStreamWriter(source, "stdout"), r.newStreamWriter(source, "stderr")
}

type stageHandle struct {
	reporter *reporter
	name     string
	start    time.Time
}

func (s *stageHandle) Done(msg string, attrs ...slog.Attr) {
	elapsed := s.reporter.now().Sub(s.start)
	attrs = append(attrs, slog.Duration("elapsed", elapsed))
	s.reporter.log(slog.LevelInfo, glyphDone, s.name, msg, attrs)
}

func (s *stageHandle) Fail(err error) {
	elapsed := s.reporter.now().Sub(s.start)
	s.reporter.log(slog.LevelError, glyphFail, s.name, err.Error(), []slog.Attr{slog.Duration("elapsed", elapsed)})
}

// log acquires the lock and emits a single non-throttled record.
func (r *reporter) log(level slog.Level, glyph, stage, msg string, attrs []slog.Attr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.emitLocked(level, glyph, stage, msg, false, attrs)
}

// throttled implements the state-change + heartbeat policy shared by Progress and
// WarnThrottled. It is identical for text and json; only rendering differs.
func (r *reporter) throttled(level slog.Level, glyph, key, msg string, attrs []slog.Attr) {
	r.mu.Lock()
	defer r.mu.Unlock()

	state := r.progress[key]
	if state == nil {
		state = &progressState{}
		r.progress[key] = state
	}

	now := r.now()

	// Interactive info-level progress redraws in place on every call: overwriting a
	// single line is not spam, so no throttling is needed there.
	if r.interactive && level == slog.LevelInfo {
		state.lastMsg = msg
		state.lastEmit = now
		state.suppressed = 0
		r.emitLocked(level, glyph, "", msg, true, attrs)
		return
	}

	if msg != state.lastMsg {
		state.lastMsg = msg
		state.lastEmit = now
		state.suppressed = 0
		r.emitLocked(level, glyph, "", msg, false, attrs)
		return
	}

	// Unchanged: suppress until the heartbeat interval elapses, then re-emit with a
	// repeat count so operators can see the state is still being observed.
	state.suppressed++
	if now.Sub(state.lastEmit) >= r.heartbeat {
		withRepeat := append(attrs, slog.Int("repeat", state.suppressed))
		state.lastEmit = now
		state.suppressed = 0
		r.emitLocked(level, glyph, "", msg, false, withRepeat)
	}
}

// emitLocked writes a record. The caller must hold r.mu.
func (r *reporter) emitLocked(level slog.Level, glyph, stage, msg string, inplace bool, attrs []slog.Attr) {
	if level < r.level {
		return
	}

	if r.format == FormatJSON {
		all := make([]slog.Attr, 0, len(attrs)+1)
		if stage != "" {
			all = append(all, slog.String("stage", stage))
		}
		// Emit durations as explicit integer milliseconds (<key>_ms) so machine
		// consumers get a self-describing unit instead of slog's raw nanoseconds.
		for _, attr := range attrs {
			if attr.Value.Kind() == slog.KindDuration {
				all = append(all, slog.Int64(attr.Key+"_ms", attr.Value.Duration().Milliseconds()))
				continue
			}
			all = append(all, attr)
		}
		r.jsonLogger.LogAttrs(context.Background(), level, msg, all...)
		return
	}

	r.textLineLocked(level, glyph, stage, msg, inplace, attrs)
}

func (r *reporter) textLineLocked(level slog.Level, glyph, stage, msg string, inplace bool, attrs []slog.Attr) {
	rendered := r.colorize(level, glyph) + " "
	if stage != "" {
		rendered += fmt.Sprintf("%-10s ", stage)
	}
	rendered += msg
	if extra := formatAttrs(attrs); extra != "" {
		rendered += "  " + extra
	}

	if inplace && r.interactive {
		// \r returns to column 0; \x1b[K clears to end of line so a shorter line does
		// not leave stale characters behind. No trailing newline: the line stays open.
		fmt.Fprintf(r.out, "\r\x1b[K%s", rendered)
		r.pendingNewline = true
		return
	}

	if r.pendingNewline {
		fmt.Fprintln(r.out)
		r.pendingNewline = false
	}

	prefix := ""
	if !r.interactive {
		prefix = r.now().UTC().Format(time.RFC3339) + " "
	}
	fmt.Fprintf(r.out, "%s%s\n", prefix, rendered)
}

func (r *reporter) colorize(level slog.Level, glyph string) string {
	if !r.color {
		return glyph
	}
	code := "36" // cyan for info
	switch {
	case level >= slog.LevelError:
		code = "31" // red
	case level >= slog.LevelWarn:
		code = "33" // yellow
	}
	return "\x1b[" + code + "m" + glyph + "\x1b[0m"
}

func formatAttrs(attrs []slog.Attr) string {
	if len(attrs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(attrs))
	for _, attr := range attrs {
		if attr.Equal(slog.Attr{}) {
			continue
		}
		if attr.Value.Kind() == slog.KindDuration {
			parts = append(parts, fmt.Sprintf("%s=%s", attr.Key, attr.Value.Duration().Round(time.Millisecond)))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%v", attr.Key, attr.Value.Any()))
	}
	return strings.Join(parts, " ")
}

// --- discard implementation ---

type discardReporter struct{}

func (discardReporter) Stage(string, string) StageHandle           { return discardStage{} }
func (discardReporter) Event(string, ...slog.Attr)                 {}
func (discardReporter) Warn(string, ...slog.Attr)                  {}
func (discardReporter) Progress(string, string, ...slog.Attr)      {}
func (discardReporter) WarnThrottled(string, string, ...slog.Attr) {}
func (discardReporter) StreamWriters(string) (io.Writer, io.Writer) {
	return io.Discard, io.Discard
}

type discardStage struct{}

func (discardStage) Done(string, ...slog.Attr) {}
func (discardStage) Fail(error)                {}
