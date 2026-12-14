package clients

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// TestTimeoutConfigOptions is the regression guard for the free(): invalid pointer
// crash. The op timeouts must NEVER be set, because they make librados unwind a pending
// mgr/mon command and free its reply buffer early; only the connect/mount phase may be
// bounded. If anyone re-adds rados_mon_op_timeout / rados_osd_op_timeout here, this fails.
func TestTimeoutConfigOptions(t *testing.T) {
	forbidden := map[string]bool{
		"rados_mon_op_timeout": true,
		"rados_osd_op_timeout": true,
	}

	options := timeoutConfigOptions(2 * time.Second)
	haveMountTimeout := false
	for _, option := range options {
		if forbidden[option.name] {
			t.Fatalf("%s must never be set: it unwinds a pending command and causes a use-after-free on the late mgr reply", option.name)
		}
		if option.name == "client_mount_timeout" {
			haveMountTimeout = true
			if option.value != "2" {
				t.Fatalf("client_mount_timeout: want %q, got %q", "2", option.value)
			}
		}
	}
	if !haveMountTimeout {
		t.Fatal("expected client_mount_timeout to bound the connect phase")
	}

	// A zero/negative timeout sets nothing (librados keeps its own defaults).
	if options := timeoutConfigOptions(0); options != nil {
		t.Fatalf("expected no options for a zero timeout, got %v", options)
	}

	// Sub-second timeouts round up to the 1s minimum rather than to 0 (which librados
	// treats as "no timeout").
	options = timeoutConfigOptions(500 * time.Millisecond)
	if len(options) != 1 || options[0].value != "1" {
		t.Fatalf("expected a 1s floor for sub-second timeouts, got %v", options)
	}
}

// These tests exercise the RWMutex guard and Close idempotency without a live cluster.
// A RADOSClusterClient with a nil connection stands in for a closed client: every method
// must report ErrConnectionClosed instead of dereferencing a nil *rados.Conn, and Close
// must be safe to call repeatedly and concurrently with those methods.

func TestRADOSClusterClientCloseIdempotent(t *testing.T) {
	client := &RADOSClusterClient{}
	client.Close()
	client.Close() // second Close must be a no-op, not a panic/double free
}

func TestRADOSClusterClientMethodsAfterCloseReportClosed(t *testing.T) {
	client := &RADOSClusterClient{}
	client.Close()

	if _, err := client.ClusterFSID(); !errors.Is(err, ErrConnectionClosed) {
		t.Fatalf("ClusterFSID: want ErrConnectionClosed, got %v", err)
	}
	if _, err := client.ClusterStatusJSON(); !errors.Is(err, ErrConnectionClosed) {
		t.Fatalf("ClusterStatusJSON: want ErrConnectionClosed, got %v", err)
	}
	if _, err := client.ApplyOrchestratorSpecs([]byte("x")); !errors.Is(err, ErrConnectionClosed) {
		t.Fatalf("ApplyOrchestratorSpecs: want ErrConnectionClosed, got %v", err)
	}
	if _, err := client.ListOrchestratorServices(""); !errors.Is(err, ErrConnectionClosed) {
		t.Fatalf("ListOrchestratorServices: want ErrConnectionClosed, got %v", err)
	}
	if _, err := client.ListOrchestratorDaemons(""); !errors.Is(err, ErrConnectionClosed) {
		t.Fatalf("ListOrchestratorDaemons: want ErrConnectionClosed, got %v", err)
	}
	if _, err := client.ListOrchestratorHosts(); !errors.Is(err, ErrConnectionClosed) {
		t.Fatalf("ListOrchestratorHosts: want ErrConnectionClosed, got %v", err)
	}
	if err := client.SetConfigKey("k", []byte("v")); !errors.Is(err, ErrConnectionClosed) {
		t.Fatalf("SetConfigKey: want ErrConnectionClosed, got %v", err)
	}
	if _, found, err := client.GetConfigKey("k"); found || !errors.Is(err, ErrConnectionClosed) {
		t.Fatalf("GetConfigKey: want (false, ErrConnectionClosed), got (%v, %v)", found, err)
	}
}

// TestRADOSClusterClientCloseRace runs many reader methods concurrently with repeated
// Close calls. With -race this proves the lock discipline is sound and Close never races
// an active (here already-closed) call. No real librados connection is involved.
func TestRADOSClusterClientCloseRace(t *testing.T) {
	client := &RADOSClusterClient{}

	var waitGroup sync.WaitGroup
	for i := 0; i < 16; i++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			for j := 0; j < 100; j++ {
				_, _ = client.ClusterStatusJSON()
				_, _ = client.ClusterFSID()
				_, _ = client.ListOrchestratorServices("")
			}
		}()
	}
	for i := 0; i < 4; i++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			for j := 0; j < 100; j++ {
				client.Close()
			}
		}()
	}
	waitGroup.Wait()
}
