package runstate

import (
	"strings"
	"testing"
)

func TestCleanCephadmLine(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		keep bool
	}{
		{"plain", "Creating mon...", "Creating mon...", true},
		{"ansi", "\x1b[32mVerifying IP\x1b[0m", "Verifying IP", true},
		{"carriage-return progress", "working... 10%\rworking... 90%", "working... 90%", true},
		{"blank", "   ", "", false},
		{"ansi-only", "\x1b[2K", "", false},
		{"secret password", "Password: s3cr3tP@ss", "Password: " + redaction, true},
		{"secret key=val", "dashboard_password=hunter2", "dashboard_password=" + redaction, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, keep := cleanCephadmLine(tc.in)
			if keep != tc.keep {
				t.Fatalf("keep=%v want %v (got %q)", keep, tc.keep, got)
			}
			if keep && got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestScrubSecretsDoesNotLeakValue(t *testing.T) {
	line := "Dashboard user admin Password: myS3cret!"
	scrubbed := scrubSecrets(line)
	if strings.Contains(scrubbed, "myS3cret!") {
		t.Fatalf("secret leaked: %q", scrubbed)
	}
	if !strings.Contains(scrubbed, redaction) {
		t.Fatalf("expected redaction marker, got %q", scrubbed)
	}
}

func TestSplitLogicalLinesHandlesHugeLine(t *testing.T) {
	// A single line larger than maxLineBuffer with no newline must be force-flushed
	// rather than buffered forever (and never hit a 64KB scanner cap).
	huge := strings.Repeat("x", maxLineBuffer+10)
	lines, remainder := splitLogicalLines([]byte(huge))
	if len(lines) != 1 || len(lines[0]) != len(huge) {
		t.Fatalf("expected huge line force-flushed intact, got %d lines", len(lines))
	}
	if len(remainder) != 0 {
		t.Fatalf("expected empty remainder, got %d bytes", len(remainder))
	}
}

func TestSplitLogicalLinesBuffersPartialTail(t *testing.T) {
	lines, remainder := splitLogicalLines([]byte("done\npartial"))
	if len(lines) != 1 || lines[0] != "done" {
		t.Fatalf("unexpected lines: %v", lines)
	}
	if string(remainder) != "partial" {
		t.Fatalf("expected partial tail retained, got %q", remainder)
	}
}
