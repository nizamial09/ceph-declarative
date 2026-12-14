package main

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nizamial09/ceph-declarative/internal/clients"
)

// fakeClusterClient is a test double for clients.ClusterClient. ClusterStatusJSON can be
// made to block until released, modelling a slow mgr reply stuck inside librados.
//
// Counters are mutex-guarded. connReplyBuffer is DELIBERATELY unsynchronized: it stands
// in for the librados reply buffer that the crash freed. A query writes it (the mgr reply
// landing in the buffer) and Close frees it. The correct single-owner actor does both on
// its own goroutine, strictly ordered, so there is no race. But if the production code
// ever shuts the connection down while a query is still in flight — the exact
// free(): invalid pointer bug — these two unsynchronized accesses overlap and `go test
// -race` fails. That is what makes the slow-query/teardown tests real regression guards.
type fakeClusterClient struct {
	mutex sync.Mutex

	statusCalls  int
	closeCalls   int
	statusErr    error
	statusJSON   []byte
	servicesJSON []byte

	connReplyBuffer int // unsynchronized on purpose; see type doc

	// When block is non-nil, ClusterStatusJSON waits on it (after signalling entered)
	// before returning, simulating a query hung in C until the test releases it.
	entered chan struct{}
	block   chan struct{}
}

func newFakeClusterClient() *fakeClusterClient {
	return &fakeClusterClient{
		statusJSON:   []byte(`{"osdmap":{"num_up_osds":3,"num_in_osds":3},"pgmap":{"pgs_by_state":[{"state_name":"active+clean","count":128}]}}`),
		servicesJSON: []byte(`[{"service_name":"mon","status":{"running":3,"size":3}}]`),
	}
}

func (f *fakeClusterClient) ClusterStatusJSON() ([]byte, error) {
	f.mutex.Lock()
	f.statusCalls++
	entered, block, statusErr, statusJSON := f.entered, f.block, f.statusErr, f.statusJSON
	f.mutex.Unlock()

	if entered != nil {
		close(entered)
	}
	if block != nil {
		<-block
	}
	// The "mgr reply" lands in the connection's reply buffer. Unsynchronized on purpose
	// (see type doc): races with a concurrent Close if the conn is torn down mid-flight.
	f.connReplyBuffer++
	if statusErr != nil {
		return nil, statusErr
	}
	return statusJSON, nil
}

func (f *fakeClusterClient) ListOrchestratorServices(string) ([]byte, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.servicesJSON, nil
}

func (f *fakeClusterClient) ListOrchestratorHosts() ([]byte, error) {
	return []byte("[]"), nil
}

func (f *fakeClusterClient) Close() {
	// Free the connection's reply buffer. Unsynchronized on purpose (see type doc): if
	// this runs while a query is still writing connReplyBuffer, -race reports the
	// use-after-free that this whole change exists to prevent.
	f.connReplyBuffer = -1
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.closeCalls++
}

func (f *fakeClusterClient) statusCallCount() int {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.statusCalls
}

func (f *fakeClusterClient) closeCallCount() int {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.closeCalls
}

// Unused interface methods.
func (f *fakeClusterClient) ClusterFSID() (string, error)                   { return "fsid", nil }
func (f *fakeClusterClient) ApplyOrchestratorSpecs([]byte) (string, error)  { return "", nil }
func (f *fakeClusterClient) ListOrchestratorDaemons(string) ([]byte, error) { return []byte("[]"), nil }
func (f *fakeClusterClient) SetConfigKey(string, []byte) error              { return nil }
func (f *fakeClusterClient) GetConfigKey(string) ([]byte, bool, error)      { return nil, false, nil }

func TestLiveActorReturnsSummary(t *testing.T) {
	fake := newFakeClusterClient()
	actor := newLiveActorWithConnector(func() (clients.ClusterClient, error) { return fake, nil })
	defer actor.stop(actorStopGrace)

	summary := actor.snapshot(2 * time.Second)
	if summary == nil {
		t.Fatal("expected a live summary")
	}
	if !summary.Available || summary.OSDsUp != 3 || summary.OSDsIn != 3 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if len(summary.Services) != 1 || summary.Services[0].Name != "mon" {
		t.Fatalf("expected mon service in summary: %+v", summary.Services)
	}
}

// TestLiveActorSlowQueryTimesOutAndStopIsPrompt is the core regression for the
// free(): invalid pointer crash: a query stuck in librados must (1) time out on the Go
// side without the caller spawning another query, and (2) let teardown return within
// the grace window WITHOUT the connection being closed while the call is still pending.
func TestLiveActorSlowQueryTimesOutAndStopIsPrompt(t *testing.T) {
	fake := newFakeClusterClient()
	fake.entered = make(chan struct{})
	fake.block = make(chan struct{})

	actor := newLiveActorWithConnector(func() (clients.ClusterClient, error) { return fake, nil })

	// First tick: the query blocks in C; snapshot must time out and return nil.
	start := time.Now()
	if summary := actor.snapshot(100 * time.Millisecond); summary != nil {
		t.Fatalf("expected nil on timeout, got %+v", summary)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("snapshot did not honour its Go-side deadline: %s", elapsed)
	}

	// Ensure the query really is in flight (inside the fake's C stand-in).
	select {
	case <-fake.entered:
	case <-time.After(time.Second):
		t.Fatal("query never started")
	}

	// Teardown while the query is still blocked: stop must return within the grace and
	// must NOT close the connection out from under the pending call.
	stopStart := time.Now()
	actor.stop(actorStopGrace)
	if elapsed := time.Since(stopStart); elapsed > time.Second {
		t.Fatalf("stop blocked on the hung query: %s", elapsed)
	}
	if calls := fake.closeCallCount(); calls != 0 {
		t.Fatalf("connection closed while query still pending (Close calls=%d)", calls)
	}

	// Release the stuck query; the actor must unwind and close the conn on its own
	// goroutine. -race verifies this Close never raced the earlier teardown.
	close(fake.block)
	deadline := time.After(2 * time.Second)
	for fake.closeCallCount() == 0 {
		select {
		case <-deadline:
			t.Fatal("actor never closed the connection after the query unblocked")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if calls := fake.statusCallCount(); calls != 1 {
		t.Fatalf("expected exactly one query, got %d", calls)
	}
}

// TestLiveActorLateResultConsumedNextTick verifies that after a timeout the next
// snapshot picks up the delayed result rather than issuing a duplicate query.
func TestLiveActorLateResultConsumedNextTick(t *testing.T) {
	fake := newFakeClusterClient()
	fake.block = make(chan struct{})

	actor := newLiveActorWithConnector(func() (clients.ClusterClient, error) { return fake, nil })
	defer actor.stop(actorStopGrace)

	if summary := actor.snapshot(20 * time.Millisecond); summary != nil {
		t.Fatalf("expected timeout nil, got %+v", summary)
	}

	// Release the query; the late result lands in the buffered channel.
	close(fake.block)

	summary := actor.snapshot(2 * time.Second)
	if summary == nil || summary.OSDsUp != 3 {
		t.Fatalf("expected late summary on next tick, got %+v", summary)
	}
	if calls := fake.statusCallCount(); calls != 1 {
		t.Fatalf("expected no duplicate query, got %d calls", calls)
	}
}

// TestLiveActorReconnectsAfterQueryError verifies a failed query drops the client and
// the next request reconnects.
func TestLiveActorReconnectsAfterQueryError(t *testing.T) {
	var connects int
	var mutex sync.Mutex
	connect := func() (clients.ClusterClient, error) {
		mutex.Lock()
		connects++
		attempt := connects
		mutex.Unlock()
		fake := newFakeClusterClient()
		if attempt == 1 {
			fake.statusErr = errors.New("mgr command failed")
		}
		return fake, nil
	}

	actor := newLiveActorWithConnector(connect)
	defer actor.stop(actorStopGrace)

	if summary := actor.snapshot(2 * time.Second); summary != nil {
		t.Fatalf("expected nil after query error, got %+v", summary)
	}
	if summary := actor.snapshot(2 * time.Second); summary == nil {
		t.Fatal("expected a summary after reconnect")
	}

	mutex.Lock()
	defer mutex.Unlock()
	if connects != 2 {
		t.Fatalf("expected a reconnect after the error, got %d connects", connects)
	}
}

// TestLiveActorConnectFailureRetries verifies a connect failure yields nil and the next
// request retries the connect.
func TestLiveActorConnectFailureRetries(t *testing.T) {
	var connects int
	var mutex sync.Mutex
	connect := func() (clients.ClusterClient, error) {
		mutex.Lock()
		connects++
		attempt := connects
		mutex.Unlock()
		if attempt == 1 {
			return nil, errors.New("connect refused")
		}
		return newFakeClusterClient(), nil
	}

	actor := newLiveActorWithConnector(connect)
	defer actor.stop(actorStopGrace)

	if summary := actor.snapshot(2 * time.Second); summary != nil {
		t.Fatalf("expected nil on connect failure, got %+v", summary)
	}
	if summary := actor.snapshot(2 * time.Second); summary == nil {
		t.Fatal("expected a summary after the connect retry succeeded")
	}

	mutex.Lock()
	defer mutex.Unlock()
	if connects != 2 {
		t.Fatalf("expected a retry after connect failure, got %d connects", connects)
	}
}

// TestLiveActorStopIdempotent verifies stop can be called more than once safely (the
// watch loop's deferred stop may follow an explicit one).
func TestLiveActorStopIdempotent(t *testing.T) {
	fake := newFakeClusterClient()
	actor := newLiveActorWithConnector(func() (clients.ClusterClient, error) { return fake, nil })
	actor.stop(actorStopGrace)
	actor.stop(actorStopGrace) // must not panic on a re-closed done channel
}
