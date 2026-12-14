package main

import (
	"strings"
	"testing"

	"github.com/nizamial09/ceph-declarative/internal/runstate"
)

func TestColumnsFromEnv(t *testing.T) {
	cases := []struct {
		value  string
		want   int
		wantOK bool
	}{
		{"180", 180, true},
		{" 200 ", 200, true},
		{"", 0, false},
		{"0", 0, false},
		{"-5", 0, false},
		{"abc", 0, false},
	}
	for _, tc := range cases {
		t.Setenv("COLUMNS", tc.value)
		got, ok := columnsFromEnv()
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("columnsFromEnv() with COLUMNS=%q = (%d, %v), want (%d, %v)", tc.value, got, ok, tc.want, tc.wantOK)
		}
	}
}

// When stdout is not a TTY (GetSize fails), COLUMNS is honored — this is the `watch` case.
func TestResolveWidthUsesColumnsWhenNotTTY(t *testing.T) {
	t.Setenv("COLUMNS", "180")
	if got := resolveWidth(0, false); got != 180 {
		t.Fatalf("non-TTY with COLUMNS=180: got %d, want 180", got)
	}

	// A real TTY size always wins over COLUMNS.
	if got := resolveWidth(72, true); got != 72 {
		t.Fatalf("TTY width should win: got %d, want 72", got)
	}
}

// With no TTY and no usable COLUMNS, the default applies.
func TestResolveWidthFallsBackToDefault(t *testing.T) {
	t.Setenv("COLUMNS", "")
	if got := resolveWidth(0, false); got != defaultTerminalWidth {
		t.Fatalf("got %d, want default %d", got, defaultTerminalWidth)
	}
}

// Long event lines must use the wider COLUMNS-derived width (no premature wrap at 100). The
// same message wraps at width 100 but stays on one line at width 180.
func TestEventsUseWiderWidth(t *testing.T) {
	longMessage := "pulling container image " + strings.Repeat("word ", 30)
	snapshot := sampleSnapshot()
	snapshot.State.Stages = []runstate.Stage{{Name: "readiness", Status: runstate.StageRunning}}
	snapshot.Events = []runstate.Event{{Level: "info", Stage: "bootstrap", Message: longMessage}}

	narrow := renderText(snapshot, nil, renderOptions{width: 100})
	wide := renderText(snapshot, nil, renderOptions{width: 180})

	if maxLineWidth(narrow) > 100 {
		t.Fatalf("width 100 should keep lines within 100, widest=%d", maxLineWidth(narrow))
	}
	if maxLineWidth(wide) <= 100 {
		t.Fatalf("width 180 should produce a line wider than 100, widest=%d", maxLineWidth(wide))
	}
}
