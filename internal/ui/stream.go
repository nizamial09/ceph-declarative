package ui

import (
	"bytes"
	"log/slog"
	"strings"
)

// lineWriter is an io.Writer that splits incoming bytes on '\n' and invokes emit
// once per complete line. It accumulates partial lines in an internal buffer rather
// than using bufio.Scanner, so it is not subject to the 64KB token cap: a single
// very long line (e.g. a cephadm progress blob) is delivered whole.
type lineWriter struct {
	buf  []byte
	emit func(line string)
}

func (w *lineWriter) Write(payload []byte) (int, error) {
	w.buf = append(w.buf, payload...)
	for {
		newlineIndex := bytes.IndexByte(w.buf, '\n')
		if newlineIndex < 0 {
			break
		}
		line := strings.TrimRight(string(w.buf[:newlineIndex]), "\r")
		w.emit(line)
		w.buf = w.buf[newlineIndex+1:]
	}
	return len(payload), nil
}

// Close flushes any trailing data not terminated by a newline. It is safe to call
// multiple times.
func (w *lineWriter) Close() error {
	if len(w.buf) > 0 {
		w.emit(strings.TrimRight(string(w.buf), "\r"))
		w.buf = nil
	}
	return nil
}

func (r *reporter) newStreamWriter(source, stream string) *lineWriter {
	return &lineWriter{
		emit: func(line string) {
			r.log(slog.LevelInfo, glyphStream, "", line,
				[]slog.Attr{slog.String("source", source), slog.String("stream", stream)})
		},
	}
}
