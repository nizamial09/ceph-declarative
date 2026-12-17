// Package cephstate holds the shared, protocol-agnostic JSON shapes and helpers for reading
// live Ceph state from the orchestrator and monitor (`orch host ls`, `orch ls`, `ceph status`).
// It is the single source of truth for decoding those payloads and for the small predicates
// several packages derive from them: host online/schedulable, service-target capping, and
// blocking-PG counting. It imports only the standard library, so every layer — the
// protocol-agnostic core (preconditions, orchestrator) and protocol providers (rgw) alike —
// can depend on it without import cycles and without leaking protocol specifics into the core.
package cephstate

import (
	"encoding/json"
	"strings"
)

// HostEntry is the subset of `ceph orch host ls --format=json` that cephdecl reads.
type HostEntry struct {
	Hostname string   `json:"hostname"`
	Addr     string   `json:"addr"`
	Status   string   `json:"status"`
	Labels   []string `json:"labels"`
}

// Online reports whether cephadm considers the host reachable. `orch host ls` leaves the
// status empty for a healthy host; any non-empty status (Offline, Maintenance, ...) is
// treated as not online.
func (h HostEntry) Online() bool {
	status := strings.ToLower(strings.TrimSpace(h.Status))
	return status == "" || status == "online"
}

// Schedulable reports whether cephadm may place daemons on the host: it must be online and
// carry neither the `_no_schedule` label nor a maintenance status.
func (h HostEntry) Schedulable() bool {
	if !h.Online() {
		return false
	}
	for _, label := range h.Labels {
		if label == "_no_schedule" {
			return false
		}
	}
	return true
}

// DecodeHosts parses a `ceph orch host ls --format=json` payload.
func DecodeHosts(raw []byte) ([]HostEntry, error) {
	var hosts []HostEntry
	if err := json.Unmarshal(raw, &hosts); err != nil {
		return nil, err
	}
	return hosts, nil
}

// ServiceEntry is the subset of `ceph orch ls --format=json` that cephdecl reads.
type ServiceEntry struct {
	ServiceType string `json:"service_type"`
	ServiceID   string `json:"service_id"`
	ServiceName string `json:"service_name"`
	Status      struct {
		Running int `json:"running"`
		Size    int `json:"size"`
	} `json:"status"`
}

// DecodeServices parses a `ceph orch ls --format=json` payload.
func DecodeServices(raw []byte) ([]ServiceEntry, error) {
	var services []ServiceEntry
	if err := json.Unmarshal(raw, &services); err != nil {
		return nil, err
	}
	return services, nil
}

// Status is the subset of `ceph status --format=json` that cephdecl reads.
type Status struct {
	OSDMap struct {
		NumOSDs   int `json:"num_osds"`
		NumUpOSDs int `json:"num_up_osds"`
		NumInOSDs int `json:"num_in_osds"`
	} `json:"osdmap"`
	PGMap struct {
		NumPGs     int `json:"num_pgs"`
		PGsByState []struct {
			StateName string `json:"state_name"`
			Count     int    `json:"count"`
		} `json:"pgs_by_state"`
	} `json:"pgmap"`
}

// DecodeStatus parses a `ceph status --format=json` payload.
func DecodeStatus(raw []byte) (Status, error) {
	var status Status
	if err := json.Unmarshal(raw, &status); err != nil {
		return Status{}, err
	}
	return status, nil
}

// blockingPGStateTokens are the PG-state tokens that mean a placement group is not yet usable
// for client I/O; their presence blocks readiness.
var blockingPGStateTokens = map[string]bool{
	"creating":   true,
	"peering":    true,
	"down":       true,
	"incomplete": true,
	"unknown":    true,
}

// BlockingPGs sums the placement groups whose state includes any blocking token. A PG's
// state_name is a '+'-joined set of tokens (e.g. "active+clean"); the PG is counted once if
// any of its tokens is blocking.
func (s Status) BlockingPGs() int {
	blockingTotal := 0
	for _, stateEntry := range s.PGMap.PGsByState {
		for _, token := range strings.Split(stateEntry.StateName, "+") {
			if blockingPGStateTokens[token] {
				blockingTotal += stateEntry.Count
				break
			}
		}
	}
	return blockingTotal
}

// EffectiveServiceTarget caps a service's desired daemon count by the number of schedulable
// hosts. For non-colocated services (one daemon per host, e.g. mon/mgr/crash) whose placement
// exceeds the available hosts (mon count:5 on 2 hosts, crash on `*`), this yields the count
// cephadm can actually reach, so convergence is judged against min(size, hosts) rather than the
// unreachable nominal size. When the schedulable host count is unknown (0), no cap is applied.
func EffectiveServiceTarget(rawTarget, schedulableHosts int) int {
	if schedulableHosts > 0 && schedulableHosts < rawTarget {
		return schedulableHosts
	}
	return rawTarget
}

// Plural returns word with an "s" suffix unless count is exactly 1.
func Plural(word string, count int) string {
	if count == 1 {
		return word
	}
	return word + "s"
}
