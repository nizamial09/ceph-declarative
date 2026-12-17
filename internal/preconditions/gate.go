package preconditions

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/cephstate"
	"github.com/nizamial09/ceph-declarative/internal/clients"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/ui"
)

const (
	defaultPollInterval = 5 * time.Second
	defaultWaitTimeout  = 15 * time.Minute
)

// ReadinessOptions controls thresholds and timing for waiting on cluster convergence.
type ReadinessOptions struct {
	// ExpectedHosts is the deduplicated set of hostnames that must be present and online
	// before readiness passes (see manifest.ParsedManifest.ExpectedHosts).
	ExpectedHosts []string
	ServiceSpecs  []manifest.OrchestratorDocument
	MinOSDs       int
	PollInterval  time.Duration
	Timeout       time.Duration
	// Reporter receives polling updates. A nil Reporter is treated as ui.Discard.
	Reporter ui.Reporter
}

// WaitForInfrastructureReadiness blocks until the cluster converges: all expected hosts are
// online, the managed cluster services present in `orch ls` have reached their host-capped
// target, every declared ServiceSpec has been deployed, and — when OSDs are expected — the
// osdmap reports enough up+in OSDs with no blocking PGs. It returns a concise, accurate
// summary of what converged, tailored to what was actually checked.
func WaitForInfrastructureReadiness(
	ctx context.Context,
	clusterClient clients.ClusterClient,
	options ReadinessOptions,
) (string, error) {
	pollInterval := options.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}

	timeout := options.Timeout
	if timeout <= 0 {
		timeout = defaultWaitTimeout
	}

	reporter := options.Reporter
	if reporter == nil {
		reporter = ui.Discard()
	}

	// Filter out OSD drive-group specs from the daemon count check (OSDs are verified via osdmap).
	var declaredServices []manifest.OrchestratorDocument
	for _, service := range options.ServiceSpecs {
		if service.ServiceType != "osd" {
			declaredServices = append(declaredServices, service)
		}
	}

	deadlineCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		metrics, err := evaluateReadinessOnce(clusterClient, options.ExpectedHosts, options.MinOSDs, declaredServices)
		if err != nil {
			// Transient check errors (mgr busy, momentary disconnects) are expected
			// during convergence: log on first occurrence / text change, then throttle.
			reporter.WarnThrottled("readiness-error", "transient readiness check error: "+err.Error())
		} else if metrics.ready() {
			final := metrics.finalSummary()
			reporter.Event("readiness satisfied", slog.String("summary", final))
			return final, nil
		} else {
			reporter.Progress("readiness", metrics.progressSummary())
		}

		select {
		case <-deadlineCtx.Done():
			return "", fmt.Errorf("timed out after %s waiting for cluster convergence: %w", timeout, deadlineCtx.Err())
		case <-ticker.C:
		}
	}
}

// readinessMetrics captures a single convergence snapshot, used to decide readiness and to
// format both the progress line and the final summary.
type readinessMetrics struct {
	expectedHosts    int
	onlineHosts      int
	schedulableHosts int

	osdExpected bool
	minOSDs     int
	osdsUp      int
	osdsIn      int
	blockingPGs int

	declaredServices bool
	serviceTotal     int
	serviceReady     int
	pendingServices  []string // declared but not yet present in orch ls
	degradedServices []string // present but running < host-capped target ("name=run/target")
}

func (m readinessMetrics) hostsReady() bool {
	return m.onlineHosts >= m.expectedHosts
}

func (m readinessMetrics) osdsReady() bool {
	if !m.osdExpected {
		return true
	}
	return m.osdsUp >= m.minOSDs && m.osdsIn >= m.minOSDs && m.blockingPGs == 0
}

func (m readinessMetrics) servicesReady() bool {
	return len(m.pendingServices) == 0 && len(m.degradedServices) == 0
}

func (m readinessMetrics) ready() bool {
	return m.hostsReady() && m.osdsReady() && m.servicesReady()
}

// finalSummary is the tailored success summary, mentioning only what was checked.
func (m readinessMetrics) finalSummary() string {
	parts := []string{fmt.Sprintf("%d %s online", m.expectedHosts, cephstate.Plural("host", m.expectedHosts))}
	if m.osdExpected {
		parts = append(parts, fmt.Sprintf("%d/%d OSDs up+in", m.osdsUp, m.osdsIn))
	}
	if m.declaredServices {
		parts = append(parts, "all services ready")
	} else {
		parts = append(parts, "core services ready")
	}
	return strings.Join(parts, ", ")
}

// progressSummary describes what is still converging while waiting.
func (m readinessMetrics) progressSummary() string {
	parts := []string{fmt.Sprintf("hosts %d/%d online", m.onlineHosts, m.expectedHosts)}
	if m.osdExpected {
		parts = append(parts, fmt.Sprintf("osds=%d/%d up+in (min %d), blocking_pgs=%d",
			m.osdsUp, m.osdsIn, m.minOSDs, m.blockingPGs))
	}
	parts = append(parts, fmt.Sprintf("services %d/%d ready", m.serviceReady, m.serviceTotal))
	if len(m.degradedServices) > 0 {
		parts = append(parts, "converging: "+strings.Join(m.degradedServices, ", "))
	}
	if len(m.pendingServices) > 0 {
		parts = append(parts, "pending: "+strings.Join(m.pendingServices, ", "))
	}
	return strings.Join(parts, " | ")
}

func evaluateReadinessOnce(
	clusterClient clients.ClusterClient,
	expectedHosts []string,
	minOSDs int,
	declaredServices []manifest.OrchestratorDocument,
) (readinessMetrics, error) {
	metrics := readinessMetrics{
		osdExpected:      minOSDs > 0,
		minOSDs:          minOSDs,
		declaredServices: len(declaredServices) > 0,
	}

	// --- Hosts: present + online, and schedulable-host count for target capping. ---
	hostsRaw, err := clusterClient.ListOrchestratorHosts()
	if err != nil {
		return readinessMetrics{}, fmt.Errorf("ceph orch host ls query failed: %w", err)
	}
	liveHosts, err := cephstate.DecodeHosts(hostsRaw)
	if err != nil {
		return readinessMetrics{}, fmt.Errorf("failed to parse ceph orch host ls JSON: %w", err)
	}
	onlineByName := make(map[string]bool, len(liveHosts))
	for _, host := range liveHosts {
		if host.Online() {
			onlineByName[host.Hostname] = true
		}
		if host.Schedulable() {
			metrics.schedulableHosts++
		}
	}
	if len(expectedHosts) > 0 {
		metrics.expectedHosts = len(expectedHosts)
		for _, name := range expectedHosts {
			if onlineByName[name] {
				metrics.onlineHosts++
			}
		}
	} else {
		// No explicit expectation: treat every online host as expected so the check passes
		// and the summary still reports the real count.
		metrics.expectedHosts = len(onlineByName)
		metrics.onlineHosts = len(onlineByName)
	}

	// --- OSDs: only when expected. ---
	if metrics.osdExpected {
		statusRaw, err := clusterClient.ClusterStatusJSON()
		if err != nil {
			return readinessMetrics{}, fmt.Errorf("ceph status query failed: %w", err)
		}
		clusterStatus, err := cephstate.DecodeStatus(statusRaw)
		if err != nil {
			return readinessMetrics{}, fmt.Errorf("failed to parse ceph status JSON: %w", err)
		}
		metrics.osdsUp = clusterStatus.OSDMap.NumUpOSDs
		metrics.osdsIn = clusterStatus.OSDMap.NumInOSDs
		metrics.blockingPGs = clusterStatus.BlockingPGs()
	}

	// --- Services: baseline (every present non-osd service) + declared-must-be-present. ---
	orchRaw, err := clusterClient.ListOrchestratorServices("")
	if err != nil {
		return readinessMetrics{}, fmt.Errorf("ceph orch ls query failed: %w", err)
	}
	liveServices, err := cephstate.DecodeServices(orchRaw)
	if err != nil {
		return readinessMetrics{}, fmt.Errorf("failed to parse ceph orch ls JSON: %w", err)
	}

	declaredCountByName := make(map[string]int, len(declaredServices))
	for _, desired := range declaredServices {
		declaredCountByName[desired.ServiceName] = desired.PlacementCount
	}
	livePresent := make(map[string]bool, len(liveServices))

	for _, live := range liveServices {
		if live.ServiceType == "osd" {
			continue
		}
		livePresent[live.ServiceName] = true

		rawTarget := live.Status.Size
		if declaredCount := declaredCountByName[live.ServiceName]; declaredCount > rawTarget {
			rawTarget = declaredCount
		}
		target := cephstate.EffectiveServiceTarget(rawTarget, metrics.schedulableHosts)

		metrics.serviceTotal++
		if target > 0 && live.Status.Running >= target {
			metrics.serviceReady++
		} else {
			metrics.degradedServices = append(metrics.degradedServices,
				fmt.Sprintf("%s=%d/%d", live.ServiceName, live.Status.Running, target))
		}
	}

	for _, desired := range declaredServices {
		if !livePresent[desired.ServiceName] {
			metrics.pendingServices = append(metrics.pendingServices, desired.ServiceName)
		}
	}

	return metrics, nil
}
