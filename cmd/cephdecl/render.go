package main

import (
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/nizamial09/ceph-declarative/internal/runstate"
)

const (
	// defaultTerminalWidth is used for wrapping when the output is not a TTY.
	defaultTerminalWidth = 100
	// maxDegradedListed caps how many degraded/pending services are named inline
	// before collapsing the remainder into a "(+N more)" hint.
	maxDegradedListed = 8
	// minWrapWidth is the floor for the wrappable region so narrow terminals still
	// produce readable (if long) lines instead of one rune per line.
	minWrapWidth = 20
)

// renderOptions carries presentation-only inputs that are not part of the run state.
type renderOptions struct {
	width      int  // terminal width used for wrapping; <=0 falls back to defaultTerminalWidth
	verbose    bool // annotate the live probe with its latency bound
	liveFailed bool // a live probe was attempted but returned nothing (timed out/failed)
}

// renderText produces the human-readable `cephdecl status` view.
func renderText(snapshot *runstate.Snapshot, live *LiveSummary, opts renderOptions) string {
	if opts.width <= 0 {
		opts.width = defaultTerminalWidth
	}

	var builder strings.Builder
	renderHeader(&builder, snapshot)
	renderErrorBlock(&builder, snapshot, opts.width)
	renderClusterHealth(&builder, live, opts)
	renderStages(&builder, snapshot.State)
	if len(snapshot.Events) > 0 {
		renderEvents(&builder, snapshot.Events, opts.width)
	}
	return builder.String()
}

// renderHeader writes the Cluster/Run lines. The pid is shown only while the run is
// live (RUNNING) or has crashed; completed runs omit the stale "pid N (exited)" noise.
func renderHeader(builder *strings.Builder, snapshot *runstate.Snapshot) {
	state := snapshot.State
	fmt.Fprintf(builder, "Cluster   %s\n", state.FSID)

	status := displayStatus(snapshot)
	elapsed := overallElapsed(state)

	if state.Status == runstate.StatusRunning || snapshot.Crashed {
		liveness := "alive"
		if snapshot.Crashed {
			liveness = "dead"
		} else if !snapshot.WorkerAlive {
			liveness = "exited"
		}
		fmt.Fprintf(builder, "Run       %s   pid %d (%s)   %s   elapsed %s\n",
			state.RunID, state.PID, liveness, status, elapsed)
		return
	}
	fmt.Fprintf(builder, "Run       %s   %s   elapsed %s\n", state.RunID, status, elapsed)
}

// renderErrorBlock writes a dedicated Error section for failed runs with the full,
// untruncated failure message wrapped to the terminal width at a 2-space indent.
func renderErrorBlock(builder *strings.Builder, snapshot *runstate.Snapshot, width int) {
	if snapshot.EffectiveStatus() != runstate.StatusFailed {
		return
	}

	const indent = "  "
	messageWidth := width - len(indent)
	if messageWidth < minWrapWidth {
		messageWidth = minWrapWidth
	}

	builder.WriteString("\nError\n")

	if snapshot.Crashed {
		builder.WriteString(indent + "worker exited unexpectedly\n")
		if strings.TrimSpace(snapshot.State.Error) != "" {
			for _, line := range wordWrap(snapshot.State.Error, messageWidth) {
				builder.WriteString(indent + line + "\n")
			}
		}
		if snapshot.CrashTail != "" {
			builder.WriteString(indent + "worker.stderr (tail):\n")
			for _, line := range strings.Split(snapshot.CrashTail, "\n") {
				builder.WriteString("    " + line + "\n")
			}
		}
		return
	}

	message := snapshot.State.Error
	if strings.TrimSpace(message) == "" {
		message = "run failed (no error message recorded)"
	}
	for _, line := range wordWrap(message, messageWidth) {
		builder.WriteString(indent + line + "\n")
	}
}

// renderClusterHealth writes the categorized, scale-safe live cluster view.
func renderClusterHealth(builder *strings.Builder, live *LiveSummary, opts renderOptions) {
	if opts.liveFailed {
		builder.WriteString("\nCluster Health\n")
		builder.WriteString("  live cluster probe failed or timed out; showing recorded state only\n")
		return
	}
	if live == nil || !live.Available {
		return
	}

	builder.WriteString("\nCluster Health")
	if opts.verbose {
		fmt.Fprintf(builder, "   (rados probe ≤%s)", liveProbeTimeout)
	}
	builder.WriteString("\n")

	if live.HostsTotal > 0 {
		fmt.Fprintf(builder, "  Hosts      %d/%d online\n", live.HostsOnline, live.HostsTotal)
	}

	if live.OSDsTotal == 0 {
		builder.WriteString("  Storage    0/0 OSDs · no OSDs deployed\n")
	} else {
		fmt.Fprintf(builder, "  Storage    %d/%d OSDs up+in · %d blocking PGs\n",
			live.OSDsUp, live.OSDsTotal, live.BlockingPGs)
	}

	// OSD services are represented by the Storage line above and verified via osdmap, so
	// exclude them here — mirroring the readiness gate, which filters osd specs out of
	// the service-count check. This also avoids a misleading "osd.x (N/0)" entry when a
	// drive group reports size 0. Each service's target is capped at the schedulable host
	// count (min(size, hosts)), so a mon with count:5 on a 2-host cluster reads 2/2, not 2/5.
	readyCount := 0
	total := 0
	readyDaemonsByType := map[string]int{}
	readyDaemonTotal := 0
	var degraded []liveServiceEntry
	for _, service := range live.Services {
		if serviceType(service.Name) == "osd" {
			continue
		}
		total++
		target := effectiveServiceTarget(service.Size, live.SchedulableHosts)
		if target > 0 && service.Running >= target {
			readyCount++
			// Aggregate by running daemon totals per service_type (matching orch ls
			// running counts), not by the number of service rows.
			readyDaemonsByType[serviceType(service.Name)] += service.Running
			readyDaemonTotal += service.Running
		} else {
			degraded = append(degraded, liveServiceEntry{Name: service.Name, Running: service.Running, Size: target})
		}
	}
	if total == 0 {
		return
	}

	types := make([]string, 0, len(readyDaemonsByType))
	for serviceTypeName := range readyDaemonsByType {
		types = append(types, serviceTypeName)
	}
	sort.Strings(types)
	aggregated := ""
	if len(types) > 0 {
		parts := make([]string, 0, len(types))
		for _, serviceTypeName := range types {
			parts = append(parts, fmt.Sprintf("%s: %d", serviceTypeName, readyDaemonsByType[serviceTypeName]))
		}
		aggregated = " (" + strings.Join(parts, ", ") + ")"
	}
	fmt.Fprintf(builder, "  Services   %d/%d ready", readyCount, total)
	if readyCount > 0 {
		fmt.Fprintf(builder, " · %d %s%s", readyDaemonTotal, plural("daemon", readyDaemonTotal), aggregated)
	}
	builder.WriteString("\n")

	if len(degraded) == 0 {
		return
	}

	sort.Slice(degraded, func(i, j int) bool { return degraded[i].Name < degraded[j].Name })
	shown := degraded
	overflow := 0
	if len(shown) > maxDegradedListed {
		overflow = len(shown) - maxDegradedListed
		shown = shown[:maxDegradedListed]
	}
	items := make([]string, 0, len(shown))
	for _, service := range shown {
		items = append(items, fmt.Sprintf("%s (%d/%d)", service.Name, service.Running, service.Size))
	}
	line := "pending/degraded: " + strings.Join(items, ", ")
	if overflow > 0 {
		line += fmt.Sprintf(" (+%d more; use --services to view all)", overflow)
	}
	// Align under the "Services" value column ("  Services   " is 13 columns wide).
	builder.WriteString("             " + line + "\n")
}

// renderStages writes the aligned stage table. Stage summaries stay on one concise line
// so the table stays aligned; the full failure text lives in the Error block.
func renderStages(builder *strings.Builder, state *runstate.State) {
	builder.WriteString("\nSTAGE        STATUS    ELAPSED  SUMMARY\n")
	for _, stage := range state.Stages {
		fmt.Fprintf(builder, "%-12s %-9s %7s  %s\n",
			stage.Name, stage.Status, stageElapsed(stage), truncate(stage.Summary, 60))
	}
}

// renderEvents writes the Recent events section, word-wrapping long messages onto
// continuation lines aligned under the message column instead of truncating them.
func renderEvents(builder *strings.Builder, events []runstate.Event, width int) {
	builder.WriteString("\nRecent events\n")
	for _, event := range events {
		source := event.Stage
		if event.Source != "" {
			source = event.Source
		}
		prefix := fmt.Sprintf("  %s %-5s %-10s ", event.TS.Local().Format("15:04:05"), event.Level, source)
		prefixWidth := utf8.RuneCountInString(prefix)
		continuation := strings.Repeat(" ", prefixWidth)

		messageWidth := width - prefixWidth
		if messageWidth < minWrapWidth {
			messageWidth = minWrapWidth
		}

		lines := wordWrap(event.Message, messageWidth)
		if len(lines) == 0 {
			lines = []string{""}
		}
		builder.WriteString(prefix + lines[0] + "\n")
		for _, line := range lines[1:] {
			builder.WriteString(continuation + line + "\n")
		}
	}
}

// renderServicesTable prints every known service as an aligned table, used by
// `cephdecl status --services`.
func renderServicesTable(live *LiveSummary) string {
	if live == nil || !live.Available {
		return "No live cluster data available.\n"
	}
	if len(live.Services) == 0 {
		return "No services reported by the cluster.\n"
	}

	services := append([]liveServiceEntry(nil), live.Services...)
	sort.Slice(services, func(i, j int) bool { return services[i].Name < services[j].Name })

	var builder strings.Builder
	writer := tabwriter.NewWriter(&builder, 0, 0, 2, ' ', 0)
	fmt.Fprintln(writer, "SERVICE\tTYPE\tRUNNING\tSTATUS")
	for _, service := range services {
		fmt.Fprintf(writer, "%s\t%s\t%d/%d\t%s\n",
			service.Name, serviceType(service.Name), service.Running, service.Size, serviceStatus(service))
	}
	_ = writer.Flush()
	return builder.String()
}

// serviceStatus classifies a single service for display.
func serviceStatus(service liveServiceEntry) string {
	switch {
	case service.Size == 0:
		return "pending"
	case service.Running < service.Size:
		return "degraded"
	default:
		return "ready"
	}
}

// effectiveServiceTarget caps a service's desired daemon count by the schedulable host count
// so non-colocated services (mon/mgr/crash) whose placement exceeds the hosts are judged
// against what cephadm can actually reach. When the host count is unknown (0), no cap applies.
func effectiveServiceTarget(rawTarget, schedulableHosts int) int {
	if schedulableHosts > 0 && schedulableHosts < rawTarget {
		return schedulableHosts
	}
	return rawTarget
}

// serviceType returns the service type prefix of a service name ("rgw.east" -> "rgw",
// "mon" -> "mon").
func serviceType(name string) string {
	if dot := strings.IndexByte(name, '.'); dot >= 0 {
		return name[:dot]
	}
	return name
}

// wordWrap wraps text to at most width runes per line, breaking on whitespace and
// hard-splitting any single word longer than width. Embedded newlines are preserved as
// paragraph breaks. It never truncates: every rune of the input appears in the output.
func wordWrap(text string, width int) []string {
	if width < 1 {
		width = 1
	}

	var lines []string
	for _, paragraph := range strings.Split(text, "\n") {
		words := strings.Fields(paragraph)
		if len(words) == 0 {
			lines = append(lines, "")
			continue
		}

		current := ""
		currentLen := 0
		for _, word := range words {
			wordLen := utf8.RuneCountInString(word)

			// Hard-split a word that cannot fit on a line by itself.
			for wordLen > width {
				if currentLen > 0 {
					lines = append(lines, current)
					current, currentLen = "", 0
				}
				runes := []rune(word)
				lines = append(lines, string(runes[:width]))
				word = string(runes[width:])
				wordLen = utf8.RuneCountInString(word)
			}

			switch {
			case currentLen == 0:
				current, currentLen = word, wordLen
			case currentLen+1+wordLen <= width:
				current += " " + word
				currentLen += 1 + wordLen
			default:
				lines = append(lines, current)
				current, currentLen = word, wordLen
			}
		}
		lines = append(lines, current)
	}
	return lines
}

func displayStatus(snapshot *runstate.Snapshot) string {
	return strings.ToUpper(string(snapshot.EffectiveStatus()))
}

func overallElapsed(state *runstate.State) string {
	end := state.UpdatedAt
	if state.Status == runstate.StatusRunning {
		end = time.Now().UTC()
	}
	return formatDuration(end.Sub(state.CreatedAt))
}

func stageElapsed(stage runstate.Stage) string {
	switch stage.Status {
	case runstate.StagePending, runstate.StageSkipped:
		return "—"
	default:
		return formatDuration(time.Duration(stage.ElapsedMS) * time.Millisecond)
	}
}

func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	minutes := int(d.Minutes())
	seconds := int(d.Seconds()) % 60
	return fmt.Sprintf("%dm%02ds", minutes, seconds)
}

// truncate shortens a single-line field (e.g. a stage summary) to max runes with an
// ellipsis. It is intentionally NOT used for the Error block or Recent events, which
// wrap instead.
func truncate(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	if max <= 1 {
		runes := []rune(s)
		return string(runes[:max])
	}
	runes := []rune(s)
	return string(runes[:max-1]) + "…"
}
