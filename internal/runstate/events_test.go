package runstate

import (
	"path/filepath"
	"testing"
)

func TestAppendAndTailEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")

	for i := 0; i < 5; i++ {
		if err := appendEvent(path, Event{Level: "info", Stage: "apply", Message: "event", Attrs: map[string]any{"n": i}}); err != nil {
			t.Fatalf("append failed: %v", err)
		}
	}

	events, err := TailEvents(path, 2)
	if err != nil {
		t.Fatalf("tail failed: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 tailed events, got %d", len(events))
	}
	// Most recent last.
	if got := events[1].Attrs["n"]; got != float64(4) {
		t.Fatalf("expected last event n=4, got %v", got)
	}
	if events[0].TS.IsZero() {
		t.Fatal("expected append to stamp a timestamp")
	}
}

func TestTailEventsMissingFile(t *testing.T) {
	events, err := TailEvents(filepath.Join(t.TempDir(), "nope.jsonl"), 5)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("expected no events, got %d", len(events))
	}
}

func TestTruncateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	_ = appendEvent(path, Event{Message: "old"})
	if err := truncateFile(path); err != nil {
		t.Fatalf("truncate failed: %v", err)
	}
	events, _ := TailEvents(path, 10)
	if len(events) != 0 {
		t.Fatalf("expected empty after truncate, got %d", len(events))
	}
}
