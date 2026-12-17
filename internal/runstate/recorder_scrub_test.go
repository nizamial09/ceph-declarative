package runstate

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
)

// TestRecorderScrubsSecretsOnErrorPaths asserts that a failing cephadm command whose argv carried
// credentials never leaks those secrets into state.json or events.jsonl via the error/event paths
// (as opposed to the cephadm byte stream, covered separately).
func TestRecorderScrubsSecretsOnErrorPaths(t *testing.T) {
	const dashboardSecret = "supersecretpass"
	const registrySecret = "regsecret"

	recorder, layout := newTestRecorder(t)
	stage := recorder.Stage("bootstrap", "starting")

	// Mirror the real chain: command_runner embeds the argv in the error, which bubbles up through
	// the bootstrap stage. Include both "--flag value" and "--flag=value" forms.
	bootstrapErr := fmt.Errorf(
		`cephadm bootstrap failed: command "cephadm bootstrap --initial-dashboard-password %s --registry-password=%s" failed: exit status 1`,
		dashboardSecret, registrySecret,
	)
	stage.Fail(bootstrapErr)
	recorder.Finish(StatusFailed, bootstrapErr)

	// Also exercise an event attribute carrying a secret.
	recorder.Event("provisioning", slog.String("dashboard_password", dashboardSecret))

	stateBytes, err := os.ReadFile(layout.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	eventBytes, err := os.ReadFile(layout.EventsPath())
	if err != nil {
		t.Fatal(err)
	}

	for name, blob := range map[string]string{"state.json": string(stateBytes), "events.jsonl": string(eventBytes)} {
		for _, secret := range []string{dashboardSecret, registrySecret} {
			if strings.Contains(blob, secret) {
				t.Fatalf("secret %q leaked into %s:\n%s", secret, name, blob)
			}
		}
		if !strings.Contains(blob, redaction) {
			t.Fatalf("expected redaction marker in %s, got:\n%s", name, blob)
		}
	}

	// Confirm the structured fields themselves are scrubbed, not just absent by luck.
	loaded, err := LoadState(layout.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(loaded.Error, dashboardSecret) || strings.Contains(loaded.Error, registrySecret) {
		t.Fatalf("state.Error retained a secret: %q", loaded.Error)
	}
	if bootstrapStage := loaded.Stage("bootstrap"); bootstrapStage == nil || strings.Contains(bootstrapStage.Summary, dashboardSecret) {
		t.Fatalf("bootstrap stage summary retained a secret: %+v", bootstrapStage)
	}

	// The status --json document is assembled from the same state + events, so if neither file
	// holds the secret, the JSON payload cannot either. Assert on a marshaled snapshot to be sure.
	snapshot, err := LoadSnapshot(layout, 50)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"state": snapshot.State, "events": snapshot.Events})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(payload), dashboardSecret) || strings.Contains(string(payload), registrySecret) {
		t.Fatalf("secret leaked into status JSON payload: %s", payload)
	}
}
