package runstate

import (
	"io"
	"os"
	"strings"
	"testing"
)

func newTestRecorder(t *testing.T) (*Recorder, *Layout) {
	t.Helper()
	root := t.TempDir()
	layout := NewLayout(root, "fsid-test")
	if err := EnsureRoot(root); err != nil {
		t.Fatal(err)
	}
	if err := layout.EnsureRunDir(); err != nil {
		t.Fatal(err)
	}
	state := NewState("run-1", "fsid-test", os.Getpid(), "/m.yaml", "/etc/ceph/ceph.conf", "",
		[]string{"manifest", "bootstrap", "apply"}, nil)
	if err := state.Write(layout.StatePath()); err != nil {
		t.Fatal(err)
	}
	return NewRecorder(nil, layout, state), layout // nil inner => Discard
}

func TestRecorderStageLifecyclePersists(t *testing.T) {
	recorder, layout := newTestRecorder(t)

	stage := recorder.Stage("manifest", "loading")
	stage.Done("parsed", nil...)

	loaded, err := LoadState(layout.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	manifestStage := loaded.Stage("manifest")
	if manifestStage.Status != StageDone {
		t.Fatalf("expected manifest done, got %s", manifestStage.Status)
	}
	if manifestStage.Summary != "parsed" {
		t.Fatalf("expected summary 'parsed', got %q", manifestStage.Summary)
	}

	events, _ := TailEvents(layout.EventsPath(), 10)
	if len(events) < 2 {
		t.Fatalf("expected stage start+done events, got %d", len(events))
	}
}

func TestRecorderFinishMarksFailure(t *testing.T) {
	recorder, layout := newTestRecorder(t)
	recorder.Stage("bootstrap", "starting") // leaves bootstrap running
	recorder.Finish(StatusFailed, io.ErrUnexpectedEOF)

	loaded, _ := LoadState(layout.StatePath())
	if loaded.Status != StatusFailed {
		t.Fatalf("expected failed run, got %s", loaded.Status)
	}
	if loaded.Error == "" {
		t.Fatal("expected error recorded")
	}
	if bootstrap := loaded.Stage("bootstrap"); bootstrap.Status != StageFailed {
		t.Fatalf("expected running stage marked failed, got %s", bootstrap.Status)
	}
}

func TestRecorderStreamTeeRawAndScrubbed(t *testing.T) {
	recorder, layout := newTestRecorder(t)
	recorder.Stage("bootstrap", "starting")

	stdoutW, _ := recorder.StreamWriters("cephadm")
	// cephadm prints the dashboard password; include ANSI and a blank line too.
	io.WriteString(stdoutW, "\x1b[32mCreating mon...\x1b[0m\n")
	io.WriteString(stdoutW, "\n")
	io.WriteString(stdoutW, "Dashboard Password: topSecret123\n")
	if closer, ok := stdoutW.(io.Closer); ok {
		closer.Close()
	}
	recorder.Finish(StatusSucceeded, nil)

	// Raw bootstrap.log keeps everything verbatim, including the secret and ANSI.
	raw, err := os.ReadFile(layout.BootstrapLogPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "topSecret123") {
		t.Fatal("expected raw bootstrap.log to retain verbatim output")
	}
	if !strings.Contains(string(raw), "\x1b[32m") {
		t.Fatal("expected raw bootstrap.log to retain ANSI bytes")
	}

	// events.jsonl must be filtered + scrubbed.
	events, _ := TailEvents(layout.EventsPath(), 50)
	var cephadmLines []string
	for _, event := range events {
		if event.Source == "cephadm" {
			cephadmLines = append(cephadmLines, event.Message)
		}
	}
	joined := strings.Join(cephadmLines, "\n")
	if strings.Contains(joined, "topSecret123") {
		t.Fatalf("secret leaked into events.jsonl: %q", joined)
	}
	if !strings.Contains(joined, redaction) {
		t.Fatalf("expected redaction in events, got %q", joined)
	}
	if strings.Contains(joined, "\x1b[") {
		t.Fatalf("ANSI leaked into events: %q", joined)
	}
	for _, line := range cephadmLines {
		if strings.TrimSpace(line) == "" {
			t.Fatal("blank line should have been dropped from events")
		}
	}
}
