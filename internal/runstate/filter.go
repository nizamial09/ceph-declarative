package runstate

import (
	"bytes"
	"regexp"
	"strings"
)

// ansiPattern matches ANSI CSI (cursor/color) and OSC escape sequences so terminal
// control bytes never reach events.jsonl or stage summaries.
var ansiPattern = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")

// secretPattern matches "<keyword> <sep> <value>" so credentials printed by cephadm
// (notably the initial dashboard password) are redacted before being recorded. The
// raw bootstrap.log is never passed through this.
// The key may carry a prefix (e.g. "dashboard_password"), so the keyword is not
// anchored with \b on the left; group 1 captures the whole key, group 2 the separator,
// and group 3 (the value, dropped) is replaced with the redaction marker.
var secretPattern = regexp.MustCompile(`(?i)([\w.-]*(?:secret[_-]?key|access[_-]?key|api[_-]?key|password|passwd|secret|token|credential))(\s*[:=]\s*)(\S+)`)

const redaction = "***REDACTED***"

// stripANSI removes ANSI escape sequences from s.
func stripANSI(s string) string {
	return ansiPattern.ReplaceAllString(s, "")
}

// scrubSecrets redacts credential-looking values in s.
func scrubSecrets(s string) string {
	return secretPattern.ReplaceAllString(s, "${1}${2}"+redaction)
}

// collapseCarriageReturns keeps only the final segment of a line that was overwritten
// in place with carriage returns (progress bars / spinners), which otherwise produce
// one noisy event per tick.
func collapseCarriageReturns(line string) string {
	if idx := strings.LastIndexByte(line, '\r'); idx >= 0 {
		return line[idx+1:]
	}
	return line
}

// cleanCephadmLine turns one raw logical line into a recordable line. It returns
// ("", false) for lines that should be dropped (blank after cleaning). It strips ANSI,
// collapses carriage-return progress, trims, and scrubs secrets.
func cleanCephadmLine(raw string) (string, bool) {
	line := collapseCarriageReturns(raw)
	line = stripANSI(line)
	line = strings.TrimSpace(line)
	if line == "" {
		return "", false
	}
	return scrubSecrets(line), true
}

// maxLineBuffer bounds the in-memory buffer for a single unterminated line so a
// pathological stream (e.g. endless output with no newline) cannot exhaust memory.
// Lines are delivered whole up to this size; beyond it the buffer is flushed.
const maxLineBuffer = 1 << 20 // 1 MiB

// splitLogicalLines consumes buf, returning complete logical lines (split on '\n')
// and the remaining partial tail. For a tail with no newline, only the segment after
// the last carriage return is retained (superseded spinner frames are dropped), and
// the tail is force-flushed if it exceeds maxLineBuffer.
func splitLogicalLines(buf []byte) (lines []string, remainder []byte) {
	for {
		idx := bytes.IndexByte(buf, '\n')
		if idx < 0 {
			break
		}
		lines = append(lines, string(buf[:idx]))
		buf = buf[idx+1:]
	}
	if cr := bytes.LastIndexByte(buf, '\r'); cr >= 0 {
		buf = buf[cr+1:]
	}
	if len(buf) > maxLineBuffer {
		lines = append(lines, string(buf))
		buf = nil
	}
	return lines, buf
}
