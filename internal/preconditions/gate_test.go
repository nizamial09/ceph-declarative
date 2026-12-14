package preconditions

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/manifest"
)

// fakeReadinessClient serves canned orch/status JSON. Each response is a function so tests
// can transition the cluster between polls. Unused ClusterClient methods return zero values.
type fakeReadinessClient struct {
	hostsFn    func() []byte
	servicesFn func() []byte
	statusFn   func() []byte
}

func (f *fakeReadinessClient) ListOrchestratorHosts() ([]byte, error) { return f.hostsFn(), nil }
func (f *fakeReadinessClient) ListOrchestratorServices(string) ([]byte, error) {
	return f.servicesFn(), nil
}
func (f *fakeReadinessClient) ClusterStatusJSON() ([]byte, error) { return f.statusFn(), nil }

func (f *fakeReadinessClient) Close()                                        {}
func (f *fakeReadinessClient) ClusterFSID() (string, error)                  { return "", nil }
func (f *fakeReadinessClient) ApplyOrchestratorSpecs([]byte) (string, error) { return "", nil }
func (f *fakeReadinessClient) ListOrchestratorDaemons(string) ([]byte, error) {
	return []byte("[]"), nil
}
func (f *fakeReadinessClient) SetConfigKey(string, []byte) error         { return nil }
func (f *fakeReadinessClient) GetConfigKey(string) ([]byte, bool, error) { return nil, false, nil }

func constBytes(s string) func() []byte { return func() []byte { return []byte(s) } }

const (
	twoHostsOnline   = `[{"hostname":"ceph","status":"","labels":["_admin"]},{"hostname":"ceph2","status":"","labels":["osd"]}]`
	oneHostOnline    = `[{"hostname":"ceph","status":"","labels":["_admin"]}]`
	twoHostsOneDown  = `[{"hostname":"ceph","status":"","labels":["_admin"]},{"hostname":"ceph2","status":"Offline","labels":["osd"]}]`
	statusCleanNoOSD = `{"osdmap":{"num_osds":0,"num_up_osds":0,"num_in_osds":0},"pgmap":{"num_pgs":0,"pgs_by_state":[]}}`
)

func baselineServices(monRunning, crashRunning, mgrRunning int) string {
	return `[` +
		`{"service_type":"mon","service_name":"mon","status":{"running":` + strconv.Itoa(monRunning) + `,"size":5}},` +
		`{"service_type":"crash","service_name":"crash","status":{"running":` + strconv.Itoa(crashRunning) + `,"size":2}},` +
		`{"service_type":"mgr","service_name":"mgr","status":{"running":` + strconv.Itoa(mgrRunning) + `,"size":2}}` +
		`]`
}

func evaluate(t *testing.T, client *fakeReadinessClient, expected []string, minOSDs int, declared []manifest.OrchestratorDocument) readinessMetrics {
	t.Helper()
	metrics, err := evaluateReadinessOnce(client, expected, minOSDs, declared)
	if err != nil {
		t.Fatalf("evaluateReadinessOnce error: %v", err)
	}
	return metrics
}

// Baseline convergence on a 2-host cluster with no OSDs or declared services: mon/crash/mgr
// cap to the 2 schedulable hosts, so the cluster is not ready at 1/2 and ready at 2/2.
func TestReadinessBaselineTwoHosts(t *testing.T) {
	expected := []string{"ceph", "ceph2"}

	converging := &fakeReadinessClient{
		hostsFn:    constBytes(twoHostsOnline),
		servicesFn: constBytes(baselineServices(1, 1, 1)), // mon 1/5(cap2), crash 1/2, mgr 1/2
		statusFn:   constBytes(statusCleanNoOSD),
	}
	metrics := evaluate(t, converging, expected, 0, nil)
	if metrics.ready() {
		t.Fatalf("cluster must not be ready while services converge: %+v", metrics)
	}
	if metrics.schedulableHosts != 2 {
		t.Fatalf("expected 2 schedulable hosts, got %d", metrics.schedulableHosts)
	}

	converged := &fakeReadinessClient{
		hostsFn:    constBytes(twoHostsOnline),
		servicesFn: constBytes(baselineServices(2, 2, 2)), // mon 2/5->cap 2/2, crash 2/2, mgr 2/2
		statusFn:   constBytes(statusCleanNoOSD),
	}
	metrics = evaluate(t, converged, expected, 0, nil)
	if !metrics.ready() {
		t.Fatalf("cluster should be ready once all services reach host-capped target: %+v", metrics)
	}
	if got := metrics.finalSummary(); got != "2 hosts online, core services ready" {
		t.Fatalf("unexpected final summary: %q", got)
	}
}

// An expected host that is offline blocks readiness.
func TestReadinessHostOffline(t *testing.T) {
	client := &fakeReadinessClient{
		hostsFn:    constBytes(twoHostsOneDown),
		servicesFn: constBytes(baselineServices(1, 1, 1)),
		statusFn:   constBytes(statusCleanNoOSD),
	}
	metrics := evaluate(t, client, []string{"ceph", "ceph2"}, 0, nil)
	if metrics.hostsReady() {
		t.Fatalf("hosts must not be ready when an expected host is offline: %+v", metrics)
	}
	if metrics.ready() {
		t.Fatal("cluster must not be ready with an offline expected host")
	}
}

// Single-host bootstrap-only manifest: mon caps to 1, mgr/crash 1/1, one host online.
func TestReadinessSingleHostBootstrap(t *testing.T) {
	client := &fakeReadinessClient{
		hostsFn: constBytes(oneHostOnline),
		// mon 1/5 (cap 1), mgr 1/1, crash 1/1
		servicesFn: constBytes(`[{"service_type":"mon","service_name":"mon","status":{"running":1,"size":5}},{"service_type":"mgr","service_name":"mgr","status":{"running":1,"size":1}},{"service_type":"crash","service_name":"crash","status":{"running":1,"size":1}}]`),
		statusFn:   constBytes(statusCleanNoOSD),
	}
	metrics := evaluate(t, client, []string{"ceph"}, 0, nil)
	if !metrics.ready() {
		t.Fatalf("single-host bootstrap should converge: %+v", metrics)
	}
	if got := metrics.finalSummary(); got != "1 host online, core services ready" {
		t.Fatalf("unexpected final summary: %q", got)
	}
}

// A host carrying _no_schedule is online but not schedulable, lowering the service cap.
func TestReadinessNoScheduleLowersCap(t *testing.T) {
	hosts := `[{"hostname":"ceph","status":"","labels":["_admin"]},{"hostname":"ceph2","status":"","labels":["_no_schedule"]}]`
	client := &fakeReadinessClient{
		hostsFn:    constBytes(hosts),
		servicesFn: constBytes(`[{"service_type":"mon","service_name":"mon","status":{"running":1,"size":5}}]`),
		statusFn:   constBytes(statusCleanNoOSD),
	}
	metrics := evaluate(t, client, []string{"ceph", "ceph2"}, 0, nil)
	if metrics.schedulableHosts != 1 {
		t.Fatalf("expected 1 schedulable host, got %d", metrics.schedulableHosts)
	}
	// mon capped to 1 schedulable host and running 1 => ready.
	if !metrics.ready() {
		t.Fatalf("mon 1/5 capped to 1 schedulable host should be ready: %+v", metrics)
	}
}

// With OSDs expected, readiness also gates on the osdmap and reports them in the summary.
func TestReadinessWithOSDsAndDeclaredService(t *testing.T) {
	declared := []manifest.OrchestratorDocument{{ServiceType: "rgw", ServiceName: "rgw.foo", PlacementCount: 1}}
	services := `[{"service_type":"mon","service_name":"mon","status":{"running":2,"size":5}},{"service_type":"crash","service_name":"crash","status":{"running":2,"size":2}},{"service_type":"rgw","service_name":"rgw.foo","status":{"running":1,"size":1}}]`

	notReadyOSD := &fakeReadinessClient{
		hostsFn:    constBytes(twoHostsOnline),
		servicesFn: constBytes(services),
		statusFn:   constBytes(`{"osdmap":{"num_osds":2,"num_up_osds":1,"num_in_osds":1},"pgmap":{"pgs_by_state":[{"state_name":"active+clean","count":1}]}}`),
	}
	metrics := evaluate(t, notReadyOSD, []string{"ceph", "ceph2"}, 2, declared)
	if metrics.ready() {
		t.Fatalf("must wait while only 1/2 OSDs up+in: %+v", metrics)
	}

	readyOSD := &fakeReadinessClient{
		hostsFn:    constBytes(twoHostsOnline),
		servicesFn: constBytes(services),
		statusFn:   constBytes(`{"osdmap":{"num_osds":2,"num_up_osds":2,"num_in_osds":2},"pgmap":{"pgs_by_state":[{"state_name":"active+clean","count":1}]}}`),
	}
	metrics = evaluate(t, readyOSD, []string{"ceph", "ceph2"}, 2, declared)
	if !metrics.ready() {
		t.Fatalf("should be ready with OSDs up+in and services converged: %+v", metrics)
	}
	if got := metrics.finalSummary(); got != "2 hosts online, 2/2 OSDs up+in, all services ready" {
		t.Fatalf("unexpected final summary: %q", got)
	}
}

// A declared service not yet present in orch ls blocks readiness.
func TestReadinessDeclaredServicePending(t *testing.T) {
	declared := []manifest.OrchestratorDocument{{ServiceType: "rgw", ServiceName: "rgw.foo", PlacementCount: 1}}
	client := &fakeReadinessClient{
		hostsFn:    constBytes(twoHostsOnline),
		servicesFn: constBytes(baselineServices(2, 2, 2)), // rgw.foo absent
		statusFn:   constBytes(statusCleanNoOSD),
	}
	metrics := evaluate(t, client, []string{"ceph", "ceph2"}, 0, declared)
	if metrics.ready() {
		t.Fatalf("declared-but-absent service must block readiness: %+v", metrics)
	}
	if len(metrics.pendingServices) != 1 || metrics.pendingServices[0] != "rgw.foo" {
		t.Fatalf("expected rgw.foo pending, got %v", metrics.pendingServices)
	}
}

// The polling loop blocks while converging and returns the summary once ready.
func TestWaitForReadinessTransitions(t *testing.T) {
	calls := 0
	client := &fakeReadinessClient{
		hostsFn: constBytes(twoHostsOnline),
		servicesFn: func() []byte {
			calls++
			if calls < 3 {
				return []byte(baselineServices(1, 1, 1)) // converging
			}
			return []byte(baselineServices(2, 2, 2)) // converged
		},
		statusFn: constBytes(statusCleanNoOSD),
	}

	summary, err := WaitForInfrastructureReadiness(context.Background(), client, ReadinessOptions{
		ExpectedHosts: []string{"ceph", "ceph2"},
		PollInterval:  time.Millisecond,
		Timeout:       5 * time.Second,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(summary, "2 hosts online") {
		t.Fatalf("unexpected summary: %q", summary)
	}
	if calls < 3 {
		t.Fatalf("expected the loop to poll until converged, got %d polls", calls)
	}
}

// Timing out while a host stays offline surfaces a clear error.
func TestWaitForReadinessTimeout(t *testing.T) {
	client := &fakeReadinessClient{
		hostsFn:    constBytes(twoHostsOneDown),
		servicesFn: constBytes(baselineServices(2, 2, 2)),
		statusFn:   constBytes(statusCleanNoOSD),
	}
	_, err := WaitForInfrastructureReadiness(context.Background(), client, ReadinessOptions{
		ExpectedHosts: []string{"ceph", "ceph2"},
		PollInterval:  time.Millisecond,
		Timeout:       20 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected a timeout error while an expected host stays offline")
	}
}
