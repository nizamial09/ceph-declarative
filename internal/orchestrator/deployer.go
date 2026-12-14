package orchestrator

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/clients"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/ui"
)

const (
	defaultHostBatchSize   = 25
	defaultApplyMaxRetries = 5
	defaultApplyRetryDelay = 4 * time.Second
)

// ApplyOptions configures batching and retry behavior for orchestrator spec submission.
type ApplyOptions struct {
	HostBatchSize int
	MaxRetries    int
	RetryDelay    time.Duration
	// Reporter receives per-batch progress. A nil Reporter is treated as ui.Discard.
	Reporter ui.Reporter
}

// ApplyHostAndServiceSpecs pushes HostSpecs in batches first, followed by ServiceSpecs.
func ApplyHostAndServiceSpecs(
	ctx context.Context,
	clusterClient clients.ClusterClient,
	parsedManifest *manifest.ParsedManifest,
	options ApplyOptions,
) error {
	hostBatchSize := options.HostBatchSize
	if hostBatchSize <= 0 {
		hostBatchSize = defaultHostBatchSize
	}

	maxRetries := options.MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultApplyMaxRetries
	}

	retryDelay := options.RetryDelay
	if retryDelay <= 0 {
		retryDelay = defaultApplyRetryDelay
	}

	reporter := options.Reporter
	if reporter == nil {
		reporter = ui.Discard()
	}

	// Step 1: Onboard or label hosts in batches before scheduling daemons on them.
	totalHosts := len(parsedManifest.HostSpecs)
	for startIndex := 0; startIndex < totalHosts; startIndex += hostBatchSize {
		endIndex := startIndex + hostBatchSize
		if endIndex > totalHosts {
			endIndex = totalHosts
		}

		batchDocs := parsedManifest.HostSpecs[startIndex:endIndex]
		payload := joinOrchestratorDocuments(batchDocs)

		output, err := applyPayloadWithRetry(ctx, clusterClient, payload, maxRetries, retryDelay)
		if err != nil {
			return fmt.Errorf("failed to apply host batch [%d:%d]: %w", startIndex+1, endIndex, err)
		}
		reporter.Event("applied host batch",
			slog.Int("from", startIndex+1),
			slog.Int("to", endIndex),
			slog.Int("total", totalHosts),
			slog.String("result", formatSingleLine(output)),
		)
	}

	// Step 2: Apply daemon ServiceSpecs (osd, rgw, mds, nfs, etc.).
	if len(parsedManifest.ServiceSpecs) > 0 {
		servicePayload := joinOrchestratorDocuments(parsedManifest.ServiceSpecs)
		output, err := applyPayloadWithRetry(ctx, clusterClient, servicePayload, maxRetries, retryDelay)
		if err != nil {
			return fmt.Errorf("failed to apply service specs: %w", err)
		}
		reporter.Event("applied service specs",
			slog.Int("count", len(parsedManifest.ServiceSpecs)),
			slog.String("result", formatSingleLine(output)),
		)
	}

	return nil
}

func joinOrchestratorDocuments(documents []manifest.OrchestratorDocument) []byte {
	var buffer bytes.Buffer
	for index, doc := range documents {
		trimmed := bytes.TrimSpace(doc.RawYAML)
		if len(trimmed) == 0 {
			continue
		}
		if index > 0 {
			buffer.WriteString("\n---\n")
		}
		buffer.Write(trimmed)
	}
	buffer.WriteByte('\n')
	return buffer.Bytes()
}

func applyPayloadWithRetry(
	ctx context.Context,
	clusterClient clients.ClusterClient,
	yamlPayload []byte,
	maxRetries int,
	retryDelay time.Duration,
) (string, error) {
	var lastErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		output, err := clusterClient.ApplyOrchestratorSpecs(yamlPayload)
		if err == nil {
			return output, nil
		}
		lastErr = err

		if attempt == maxRetries {
			break
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(retryDelay):
		}
	}

	return "", lastErr
}

func formatSingleLine(rawOutput string) string {
	trimmed := bytes.TrimSpace([]byte(rawOutput))
	if len(trimmed) == 0 {
		return "ok"
	}
	return string(bytes.ReplaceAll(trimmed, []byte("\n"), []byte(" | ")))
}
