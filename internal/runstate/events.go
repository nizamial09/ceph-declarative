package runstate

import (
	"bufio"
	"encoding/json"
	"os"
	"time"
)

// Event is one structured record in the append-only events.jsonl feed.
type Event struct {
	TS      time.Time      `json:"ts"`
	Level   string         `json:"level"`
	Stage   string         `json:"stage,omitempty"`
	Source  string         `json:"source,omitempty"` // e.g. "cephadm"
	Stream  string         `json:"stream,omitempty"` // "stdout" | "stderr"
	Message string         `json:"msg"`
	Attrs   map[string]any `json:"attrs,omitempty"`
}

// appendEvent appends one JSONL record to path, creating it if needed.
func appendEvent(path string, event Event) error {
	if event.TS.IsZero() {
		event.TS = time.Now().UTC()
	}
	line, err := json.Marshal(event)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, filePerm)
	if err != nil {
		return err
	}
	defer file.Close()
	line = append(line, '\n')
	_, err = file.Write(line)
	return err
}

// TailEvents returns the last n parsed events from path (most recent last). Malformed
// lines are skipped. A missing file yields an empty slice.
func TailEvents(path string, n int) ([]Event, error) {
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	// cephadm lines can be long; raise the scanner cap generously.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var events []Event
	for scanner.Scan() {
		raw := scanner.Bytes()
		if len(raw) == 0 {
			continue
		}
		var event Event
		if err := json.Unmarshal(raw, &event); err != nil {
			continue
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	if n > 0 && len(events) > n {
		events = events[len(events)-n:]
	}
	return events, nil
}

// truncateFile empties a file (creating it) so a fresh run does not inherit prior
// output. Used under the apply lock when starting a run.
func truncateFile(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, filePerm)
	if err != nil {
		return err
	}
	return file.Close()
}
