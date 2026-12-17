package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/bootstrap"
	"github.com/nizamial09/ceph-declarative/internal/clients"
	"github.com/nizamial09/ceph-declarative/internal/discovery"
	"github.com/nizamial09/ceph-declarative/internal/manifest"
	"github.com/nizamial09/ceph-declarative/internal/runstate"
	"golang.org/x/term"
)

const liveProbeTimeout = 2 * time.Second

func runStatus(args []string) error {
	flags := flag.NewFlagSet("status", flag.ContinueOnError)
	fsidFlag := flags.String("fsid", "", "Target cluster FSID (default: most recent run)")
	manifestFlag := flags.String("manifest", "", "Resolve the target FSID from this manifest")
	stateDir := flags.String("state-dir", runstate.DefaultRoot, "Root directory for run state")
	eventsN := flags.Int("events", 5, "Number of recent events to show")
	watch := flags.Bool("watch", false, "Live-refreshing status; exits 0 on success, 1 on failure")
	flags.BoolVar(watch, "w", false, "Shorthand for --watch")
	logs := flags.Bool("logs", false, "Show raw cephadm bootstrap.log instead of status")
	tail := flags.Int("tail", 0, "With --logs: show only the last N lines (0 = all)")
	follow := flags.Bool("follow", false, "With --logs: keep following the log (tail -f style)")
	flags.BoolVar(follow, "f", false, "Shorthand for --follow")
	asJSON := flags.Bool("json", false, "Emit a single machine-readable JSON document")
	servicesList := flags.Bool("services", false, "List all services in an aligned table")
	verbose := flags.Bool("verbose", false, "Show extra detail (e.g. live probe latency)")
	flags.BoolVar(verbose, "v", false, "Shorthand for --verbose")
	if err := flags.Parse(args); err != nil {
		return err
	}

	layout, err := resolveTarget(*stateDir, *fsidFlag, *manifestFlag)
	if err != nil {
		return err
	}

	switch {
	case *logs:
		return showLogs(layout, *tail, *follow)
	case *servicesList:
		return showServices(layout, *stateDir)
	case *watch:
		return watchStatus(layout, *stateDir, *eventsN, *verbose)
	case *asJSON:
		return printJSONStatus(layout, *stateDir, *eventsN)
	default:
		snapshot, err := loadStatusSnapshot(layout, *stateDir, *eventsN)
		if err != nil {
			return err
		}
		live := maybeLive(snapshot)
		opts := renderOptions{
			width:      terminalWidth(),
			verbose:    *verbose,
			liveFailed: live == nil && liveEnrichmentEligible(snapshot.State),
		}
		fmt.Fprint(os.Stdout, renderText(snapshot, live, opts))
		return nil
	}
}

// terminalWidth returns the width to wrap output to. It prefers the real stdout terminal
// size, then the COLUMNS environment variable (exported by procps-ng `watch`, which pipes
// our stdout so GetSize fails), and finally defaultTerminalWidth.
func terminalWidth() int {
	width, _, err := term.GetSize(int(os.Stdout.Fd()))
	return resolveWidth(width, err == nil)
}

// resolveWidth implements the width-selection policy independently of os.Stdout so it can be
// unit-tested: the TTY size wins when available, else COLUMNS, else the default.
func resolveWidth(ttyWidth int, ttyOK bool) int {
	if ttyOK && ttyWidth > 0 {
		return ttyWidth
	}
	if width, ok := columnsFromEnv(); ok {
		return width
	}
	return defaultTerminalWidth
}

// columnsFromEnv parses a positive COLUMNS value, if present and valid.
func columnsFromEnv() (int, bool) {
	width, err := strconv.Atoi(strings.TrimSpace(os.Getenv("COLUMNS")))
	if err != nil || width <= 0 {
		return 0, false
	}
	return width, true
}

// showServices prints the full aligned services table for `cephdecl status --services`.
func showServices(layout *runstate.Layout, stateDir string) error {
	snapshot, err := loadStatusSnapshot(layout, stateDir, 0)
	if err != nil {
		return err
	}
	live := maybeLive(snapshot)
	fmt.Fprint(os.Stdout, renderServicesTable(live))
	return nil
}

// discoverClustersForStatus is the unified discovery seam used by status for default-target
// resolution and external-cluster synthesis; overridable in tests.
var discoverClustersForStatus = func(stateDir string) ([]discovery.DiscoveredCluster, error) {
	return discovery.Discover(discovery.Options{StateDir: stateDir})
}

// verifyExternalClusterReachable connects read-only and verifies the live FSID of an externally
// bootstrapped cluster that has no cephdecl run state yet; overridable in tests so status stays
// offline-testable.
var verifyExternalClusterReachable = func(fsid, configPath, keyringPath string) error {
	client, err := clients.NewRADOSClusterClientWithTimeout(configPath, keyringPath, "admin", liveProbeTimeout)
	if err != nil {
		return err
	}
	defer client.Close()
	_, err = bootstrap.VerifyLiveClusterFSID(client, fsid)
	return err
}

// resolveTarget picks the run directory: explicit --fsid wins, then -f manifest, then unified
// discovery (a single local cluster — cephdecl-managed or external — is selected automatically;
// 2+ require --fsid), falling back to the latest pointer.
func resolveTarget(stateDir, fsid, manifestPath string) (*runstate.Layout, error) {
	switch {
	case fsid != "":
		return runstate.NewLayout(stateDir, fsid), nil
	case manifestPath != "":
		parsed, err := manifest.LoadManifest(manifestPath)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve FSID from manifest: %w", err)
		}
		if parsed.TargetFSID == "" {
			return nil, fmt.Errorf("manifest has no resolvable FSID")
		}
		return runstate.NewLayout(stateDir, parsed.TargetFSID), nil
	default:
		return resolveDefaultTarget(stateDir)
	}
}

// resolveDefaultTarget selects the target FSID when none was given: a single discovered cluster is
// used directly; 2+ fail fast with the same disambiguation error as apply/plan, listing all FSIDs;
// if discovery finds none it falls back to the most-recent-run pointer.
func resolveDefaultTarget(stateDir string) (*runstate.Layout, error) {
	clusters, err := discoverClustersForStatus(stateDir)
	if err == nil && len(clusters) > 0 {
		if len(clusters) == 1 {
			return runstate.NewLayout(stateDir, clusters[0].FSID), nil
		}
		return nil, fmt.Errorf("multiple local Ceph clusters found (%s); pass --fsid <uuid> to choose one",
			strings.Join(discovery.FSIDs(clusters), ", "))
	}
	latest, err := runstate.ReadLatest(stateDir)
	if err != nil {
		return nil, fmt.Errorf("no target specified and no recent run found (use --fsid or -f): %w", err)
	}
	return runstate.NewLayout(stateDir, latest), nil
}

// loadStatusSnapshot loads the run snapshot for a target. When no state.json exists but the FSID is
// an externally bootstrapped cluster, it synthesizes a read-only snapshot (writing nothing) instead
// of failing, so status reports the external cluster using the identical state/stage schema.
func loadStatusSnapshot(layout *runstate.Layout, stateDir string, eventsN int) (*runstate.Snapshot, error) {
	snapshot, err := runstate.LoadSnapshot(layout, eventsN)
	if err == nil {
		return snapshot, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if cluster, found := findDiscoveredCluster(stateDir, layout.FSID); found {
		return synthesizeExternalSnapshot(layout, cluster), nil
	}
	return nil, err
}

// findDiscoveredCluster returns the discovered cluster matching fsid, if any.
func findDiscoveredCluster(stateDir, fsid string) (discovery.DiscoveredCluster, bool) {
	clusters, err := discoverClustersForStatus(stateDir)
	if err != nil {
		return discovery.DiscoveredCluster{}, false
	}
	normalized := manifest.NormalizeFSID(fsid)
	for _, cluster := range clusters {
		if cluster.FSID == normalized {
			return cluster, true
		}
	}
	return discovery.DiscoveredCluster{}, false
}

// synthesizeExternalSnapshot builds an in-memory, read-only snapshot for an externally bootstrapped
// cluster that cephdecl has not applied to yet. It writes nothing to disk: cephdecl stages are
// marked skipped with concise reasons, and the overall status reflects live reachability (succeeded
// when the cluster answers and its FSID matches, failed with the connection error otherwise).
func synthesizeExternalSnapshot(layout *runstate.Layout, cluster discovery.DiscoveredCluster) *runstate.Snapshot {
	stageNames := baseStages
	state := runstate.NewState("", cluster.FSID, 0, "", cluster.ConfigPath, cluster.KeyringPath,
		stageNames, externalStageSummaries(stageNames))
	if err := verifyExternalClusterReachable(cluster.FSID, cluster.ConfigPath, cluster.KeyringPath); err != nil {
		state.Status = runstate.StatusFailed
		state.Error = fmt.Sprintf("cluster unreachable or FSID mismatch: %v", err)
	} else {
		state.Status = runstate.StatusSucceeded
	}
	return &runstate.Snapshot{Layout: layout, State: state}
}

// externalStageSummaries marks every pipeline stage skipped with a concise, existing-style reason
// for an externally bootstrapped cluster with no cephdecl run yet.
func externalStageSummaries(stageNames []string) map[string]string {
	summaries := make(map[string]string, len(stageNames))
	for _, name := range stageNames {
		if name == "bootstrap" {
			summaries[name] = "cluster already exists (externally bootstrapped)"
			continue
		}
		summaries[name] = "no cephdecl apply has run on this cluster"
	}
	return summaries
}

// --- live RADOS enrichment ---

// LiveSummary is the short-timeout cluster read shown alongside file state.
type LiveSummary struct {
	Available        bool               `json:"available"`
	OSDsUp           int                `json:"osds_up"`
	OSDsIn           int                `json:"osds_in"`
	OSDsTotal        int                `json:"osds_total"`
	BlockingPGs      int                `json:"blocking_pgs"`
	HostsOnline      int                `json:"hosts_online"`
	HostsTotal       int                `json:"hosts_total"`
	SchedulableHosts int                `json:"schedulable_hosts"`
	Services         []liveServiceEntry `json:"services,omitempty"`
}

type liveServiceEntry struct {
	Name    string `json:"name"`
	Running int    `json:"running"`
	Size    int    `json:"size"`
}

// maybeLive performs a one-shot, best-effort live read if bootstrap has completed or
// been skipped and the config/keyring are readable. It never blocks longer than
// liveProbeTimeout waiting for the cluster, and never longer than actorStopGrace on
// teardown.
func maybeLive(snapshot *runstate.Snapshot) *LiveSummary {
	if !liveEnrichmentEligible(snapshot.State) {
		return nil
	}
	actor := newLiveActor(snapshot.State.ConfigPath, snapshot.State.KeyringPath)
	defer actor.stop(actorStopGrace)
	return actor.snapshot(liveProbeTimeout)
}

func liveEnrichmentEligible(state *runstate.State) bool {
	bootstrapStage := state.Stage("bootstrap")
	if bootstrapStage == nil {
		return false
	}
	if bootstrapStage.Status != runstate.StageDone && bootstrapStage.Status != runstate.StageSkipped {
		return false
	}
	if state.ConfigPath == "" || !fileReadable(state.ConfigPath) {
		return false
	}
	return true
}

func fileReadable(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = file.Close()
	return true
}

// actorStopGrace bounds how long teardown waits for the live actor to close its RADOS
// connection. If the actor is still blocked inside librados (a slow mgr reply) when the
// grace elapses, teardown returns and leaves the goroutine to unwind on its own; we do
// NOT call Close() from the outside, so no shutdown ever races a pending C++ command.
const actorStopGrace = 200 * time.Millisecond

// liveActor is the single owner of a RADOS connection for status enrichment. Exactly
// one goroutine performs connect, query, and close, so C-side calls are never issued
// concurrently and the connection is never shut down out from under an in-flight
// command. Callers interact only through channels, with Go-side deadlines; a slow mgr
// reply blocks the actor's own goroutine, never the renderer.
type liveActor struct {
	connect func() (clients.ClusterClient, error)

	request chan struct{}     // buffered(1): ask the actor for a fresh snapshot
	result  chan *LiveSummary // buffered(1): the actor delivers a snapshot (or nil)
	done    chan struct{}     // closed to ask the actor to shut down
	stopped chan struct{}     // closed by the actor once its goroutine has returned

	stopOnce sync.Once
	pending  bool // caller-side only: a request is outstanding and not yet answered
}

// newLiveActor starts an actor that connects to the live cluster from the given paths.
func newLiveActor(configPath, keyringPath string) *liveActor {
	return newLiveActorWithConnector(func() (clients.ClusterClient, error) {
		return clients.NewRADOSClusterClientWithTimeout(configPath, keyringPath, "admin", liveProbeTimeout)
	})
}

// newLiveActorWithConnector starts an actor using the given connect function. The
// connector seam keeps the actor testable without a live cluster.
func newLiveActorWithConnector(connect func() (clients.ClusterClient, error)) *liveActor {
	actor := &liveActor{
		connect: connect,
		request: make(chan struct{}, 1),
		result:  make(chan *LiveSummary, 1),
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
	go actor.run()
	return actor
}

// run is the actor goroutine: the sole owner of the connection. It lazily connects on
// first request, reuses a healthy client, and drops it after any error. Both the
// connect and the query run inline here, so if librados blocks, only this goroutine
// blocks. result is buffered(1) so delivering a late answer never wedges the actor.
func (actor *liveActor) run() {
	defer close(actor.stopped)
	var client clients.ClusterClient
	defer func() {
		if client != nil {
			client.Close()
		}
	}()

	for {
		select {
		case <-actor.done:
			return
		case <-actor.request:
			if client == nil {
				connected, err := actor.connect()
				if err != nil {
					actor.result <- nil
					continue
				}
				client = connected
			}
			summary, err := queryLive(client)
			if err != nil {
				client.Close()
				client = nil
				actor.result <- nil
				continue
			}
			actor.result <- summary
		}
	}
}

// snapshot asks for a live summary and waits up to timeout for it. On timeout it
// returns nil WITHOUT cancelling the actor or issuing another request: the actor stays
// in its C call until the mgr replies, and the next snapshot call will pick up that
// late result before issuing a fresh request. Callers render file state meanwhile.
func (actor *liveActor) snapshot(timeout time.Duration) *LiveSummary {
	if !actor.pending {
		select {
		case actor.request <- struct{}{}:
			actor.pending = true
		default:
			// A prior request is still buffered/unconsumed; fall through and wait.
		}
	}
	select {
	case summary := <-actor.result:
		actor.pending = false
		return summary
	case <-time.After(timeout):
		return nil
	}
}

// stop asks the actor to close its connection and waits up to grace for it. If the
// actor is still blocked inside librados when grace elapses, stop returns and leaves
// the goroutine to finish on its own; the process can then exit cleanly without ever
// shutting the connection down from another goroutine. stop is safe to call once.
func (actor *liveActor) stop(grace time.Duration) {
	actor.stopOnce.Do(func() {
		close(actor.done)
	})
	select {
	case <-actor.stopped:
	case <-time.After(grace):
	}
}

func queryLive(client clients.ClusterClient) (*LiveSummary, error) {
	statusRaw, err := client.ClusterStatusJSON()
	if err != nil {
		return nil, err
	}
	var status struct {
		OSDMap struct {
			NumOSDs   int `json:"num_osds"`
			NumUpOSDs int `json:"num_up_osds"`
			NumInOSDs int `json:"num_in_osds"`
		} `json:"osdmap"`
		PGMap struct {
			PGsByState []struct {
				StateName string `json:"state_name"`
				Count     int    `json:"count"`
			} `json:"pgs_by_state"`
		} `json:"pgmap"`
	}
	if err := json.Unmarshal(statusRaw, &status); err != nil {
		return nil, err
	}

	summary := &LiveSummary{
		Available:   true,
		OSDsUp:      status.OSDMap.NumUpOSDs,
		OSDsIn:      status.OSDMap.NumInOSDs,
		OSDsTotal:   status.OSDMap.NumOSDs,
		BlockingPGs: countBlocking(status.PGMap.PGsByState),
	}

	if hostsRaw, err := client.ListOrchestratorHosts(); err == nil {
		var hosts []struct {
			Status string   `json:"status"`
			Labels []string `json:"labels"`
		}
		if json.Unmarshal(hostsRaw, &hosts) == nil {
			summary.HostsTotal = len(hosts)
			for _, host := range hosts {
				if hostOnline(host.Status) {
					summary.HostsOnline++
				}
				if hostSchedulable(host.Status, host.Labels) {
					summary.SchedulableHosts++
				}
			}
		}
	}

	if servicesRaw, err := client.ListOrchestratorServices(""); err == nil {
		var services []struct {
			ServiceName string `json:"service_name"`
			Status      struct {
				Running int `json:"running"`
				Size    int `json:"size"`
			} `json:"status"`
		}
		if json.Unmarshal(servicesRaw, &services) == nil {
			for _, svc := range services {
				summary.Services = append(summary.Services, liveServiceEntry{
					Name: svc.ServiceName, Running: svc.Status.Running, Size: svc.Status.Size,
				})
			}
		}
	}
	return summary, nil
}

func hostOnline(status string) bool {
	normalized := strings.ToLower(strings.TrimSpace(status))
	return normalized == "" || normalized == "online"
}

func hostSchedulable(status string, labels []string) bool {
	if !hostOnline(status) {
		return false
	}
	for _, label := range labels {
		if label == "_no_schedule" {
			return false
		}
	}
	return true
}

var blockingPGTokens = map[string]bool{
	"creating": true, "peering": true, "down": true, "incomplete": true, "unknown": true,
}

func countBlocking(states []struct {
	StateName string `json:"state_name"`
	Count     int    `json:"count"`
}) int {
	total := 0
	for _, entry := range states {
		for _, token := range splitPlus(entry.StateName) {
			if blockingPGTokens[token] {
				total += entry.Count
				break
			}
		}
	}
	return total
}

func splitPlus(s string) []string {
	var out []string
	current := ""
	for _, r := range s {
		if r == '+' {
			out = append(out, current)
			current = ""
			continue
		}
		current += string(r)
	}
	return append(out, current)
}

// --- logs ---

func showLogs(layout *runstate.Layout, tail int, follow bool) error {
	path := layout.BootstrapLogPath()
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("no bootstrap log yet for cluster %s", layout.FSID)
		}
		return err
	}
	defer file.Close()

	if tail > 0 {
		if err := seekToTail(file, tail); err != nil {
			return err
		}
	}
	if _, err := io.Copy(os.Stdout, file); err != nil {
		return err
	}
	if !follow {
		return nil
	}

	// Follow: poll for appended bytes until the run reaches a terminal state.
	for {
		time.Sleep(500 * time.Millisecond)
		if _, err := io.Copy(os.Stdout, file); err != nil {
			return err
		}
		if state, err := runstate.LoadState(layout.StatePath()); err == nil && state.Status != runstate.StatusRunning {
			// Drain any final bytes then stop.
			_, _ = io.Copy(os.Stdout, file)
			return nil
		}
	}
}

func seekToTail(file *os.File, lines int) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	const chunk = 8192
	var (
		offset   = info.Size()
		found    int
		position int64
	)
	buf := make([]byte, chunk)
	for offset > 0 {
		readSize := int64(chunk)
		if offset < readSize {
			readSize = offset
		}
		offset -= readSize
		if _, err := file.ReadAt(buf[:readSize], offset); err != nil && err != io.EOF {
			return err
		}
		for i := int(readSize) - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				found++
				if found > lines {
					position = offset + int64(i) + 1
					_, err := file.Seek(position, io.SeekStart)
					return err
				}
			}
		}
	}
	_, err = file.Seek(0, io.SeekStart)
	return err
}

// --- watch ---

func watchStatus(layout *runstate.Layout, stateDir string, eventsN int, verbose bool) error {
	interactive := term.IsTerminal(int(os.Stdout.Fd()))
	var actor *liveActor
	defer func() {
		if actor != nil {
			actor.stop(actorStopGrace)
		}
	}()

	lastSignature := ""
	for {
		snapshot, err := loadStatusSnapshot(layout, stateDir, eventsN)
		if err != nil {
			return err
		}

		var live *LiveSummary
		eligible := liveEnrichmentEligible(snapshot.State)
		if eligible {
			if actor == nil {
				actor = newLiveActor(snapshot.State.ConfigPath, snapshot.State.KeyringPath)
			}
			// On timeout this returns nil and we render file state only; the actor stays
			// in its C call so a late mgr reply never corrupts librados state.
			live = actor.snapshot(liveProbeTimeout)
		}

		opts := renderOptions{
			width:      terminalWidth(),
			verbose:    verbose,
			liveFailed: eligible && live == nil,
		}
		rendered := renderText(snapshot, live, opts)
		if interactive {
			// Clear the whole screen and home the cursor so a shorter redraw never
			// leaves stale (e.g. previously-wrapped) lines behind.
			fmt.Fprint(os.Stdout, "\x1b[2J\x1b[H"+rendered)
		} else if signature := watchSignature(snapshot); signature != lastSignature {
			lastSignature = signature
			fmt.Fprint(os.Stdout, rendered)
		}

		switch snapshot.EffectiveStatus() {
		case runstate.StatusSucceeded:
			return nil
		case runstate.StatusFailed:
			return fmt.Errorf("run %s failed", snapshot.State.RunID)
		}

		time.Sleep(2 * time.Second)
	}
}

// watchSignature is a compact fingerprint of the parts that matter for change
// detection in non-TTY watch mode.
func watchSignature(snapshot *runstate.Snapshot) string {
	signature := string(snapshot.EffectiveStatus())
	for _, stage := range snapshot.State.Stages {
		signature += "|" + stage.Name + ":" + string(stage.Status) + ":" + stage.Summary
	}
	return signature
}

// --- JSON ---

func printJSONStatus(layout *runstate.Layout, stateDir string, eventsN int) error {
	snapshot, err := loadStatusSnapshot(layout, stateDir, eventsN)
	if err != nil {
		return err
	}
	live := maybeLive(snapshot)

	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(statusDocument(snapshot, live))
}

// statusDocument assembles the --json payload. Kept separate so it is unit-testable
// without capturing stdout.
func statusDocument(snapshot *runstate.Snapshot, live *LiveSummary) map[string]any {
	document := map[string]any{
		"state":        snapshot.State,
		"worker_alive": snapshot.WorkerAlive,
		"crashed":      snapshot.Crashed,
		"events":       snapshot.Events,
	}
	if snapshot.CrashTail != "" {
		document["crash_tail"] = snapshot.CrashTail
	}
	if live != nil {
		document["live"] = live
	}
	return document
}
