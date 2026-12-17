package cephstate

import "testing"

func TestHostEntryOnline(t *testing.T) {
	cases := []struct {
		name   string
		status string
		want   bool
	}{
		{"empty is online", "", true},
		{"lowercase online", "online", true},
		{"mixed case online", "Online", true},
		{"padded online", "  online  ", true},
		{"offline", "Offline", false},
		{"maintenance", "maintenance", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := (HostEntry{Status: tc.status}).Online(); got != tc.want {
				t.Fatalf("Online(%q) = %v, want %v", tc.status, got, tc.want)
			}
		})
	}
}

func TestHostEntrySchedulable(t *testing.T) {
	cases := []struct {
		name   string
		status string
		labels []string
		want   bool
	}{
		{"online no labels", "online", nil, true},
		{"online other labels", "", []string{"mon", "mgr"}, true},
		{"online but no_schedule", "online", []string{"_no_schedule"}, false},
		{"offline", "offline", nil, false},
		{"offline with no_schedule", "offline", []string{"_no_schedule"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := (HostEntry{Status: tc.status, Labels: tc.labels}).Schedulable()
			if got != tc.want {
				t.Fatalf("Schedulable(%q, %v) = %v, want %v", tc.status, tc.labels, got, tc.want)
			}
		})
	}
}

func TestDecodeHosts(t *testing.T) {
	raw := []byte(`[{"hostname":"h1","addr":"10.0.0.1","status":"","labels":["_admin"]},
	                {"hostname":"h2","status":"Offline"}]`)
	hosts, err := DecodeHosts(raw)
	if err != nil {
		t.Fatalf("DecodeHosts: %v", err)
	}
	if len(hosts) != 2 {
		t.Fatalf("want 2 hosts, got %d", len(hosts))
	}
	if hosts[0].Hostname != "h1" || hosts[0].Addr != "10.0.0.1" || !hosts[0].Online() {
		t.Fatalf("host[0] decoded wrong: %+v", hosts[0])
	}
	if hosts[1].Online() {
		t.Fatalf("host[1] should be offline: %+v", hosts[1])
	}
	if _, err := DecodeHosts([]byte("not json")); err == nil {
		t.Fatal("expected decode error for malformed JSON")
	}
}

func TestDecodeServices(t *testing.T) {
	raw := []byte(`[{"service_type":"mon","service_name":"mon","status":{"running":3,"size":5}}]`)
	services, err := DecodeServices(raw)
	if err != nil {
		t.Fatalf("DecodeServices: %v", err)
	}
	if len(services) != 1 {
		t.Fatalf("want 1 service, got %d", len(services))
	}
	if services[0].ServiceName != "mon" || services[0].Status.Running != 3 || services[0].Status.Size != 5 {
		t.Fatalf("service decoded wrong: %+v", services[0])
	}
}

func TestStatusBlockingPGs(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"all clean", `{"pgmap":{"pgs_by_state":[{"state_name":"active+clean","count":64}]}}`, 0},
		{"peering blocks", `{"pgmap":{"pgs_by_state":[{"state_name":"peering","count":4}]}}`, 4},
		{"compound blocking token", `{"pgmap":{"pgs_by_state":[{"state_name":"active+undersized+creating","count":7}]}}`, 7},
		{"mixed", `{"pgmap":{"pgs_by_state":[{"state_name":"active+clean","count":10},{"state_name":"down","count":2},{"state_name":"unknown","count":1}]}}`, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, err := DecodeStatus([]byte(tc.raw))
			if err != nil {
				t.Fatalf("DecodeStatus: %v", err)
			}
			if got := status.BlockingPGs(); got != tc.want {
				t.Fatalf("BlockingPGs() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestDecodeStatusOSDMap(t *testing.T) {
	status, err := DecodeStatus([]byte(`{"osdmap":{"num_osds":6,"num_up_osds":5,"num_in_osds":4}}`))
	if err != nil {
		t.Fatalf("DecodeStatus: %v", err)
	}
	if status.OSDMap.NumOSDs != 6 || status.OSDMap.NumUpOSDs != 5 || status.OSDMap.NumInOSDs != 4 {
		t.Fatalf("osdmap decoded wrong: %+v", status.OSDMap)
	}
}

func TestEffectiveServiceTarget(t *testing.T) {
	cases := []struct {
		name             string
		rawTarget        int
		schedulableHosts int
		want             int
	}{
		{"unknown hosts no cap", 5, 0, 5},
		{"hosts exceed target no cap", 3, 5, 3},
		{"hosts cap target", 5, 2, 2},
		{"equal no cap", 3, 3, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectiveServiceTarget(tc.rawTarget, tc.schedulableHosts); got != tc.want {
				t.Fatalf("EffectiveServiceTarget(%d, %d) = %d, want %d",
					tc.rawTarget, tc.schedulableHosts, got, tc.want)
			}
		})
	}
}

func TestPlural(t *testing.T) {
	if got := Plural("host", 1); got != "host" {
		t.Fatalf("Plural singular = %q", got)
	}
	if got := Plural("host", 0); got != "hosts" {
		t.Fatalf("Plural zero = %q", got)
	}
	if got := Plural("host", 2); got != "hosts" {
		t.Fatalf("Plural plural = %q", got)
	}
}
