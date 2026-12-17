package plan

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestActionMarker(t *testing.T) {
	cases := map[Action]string{
		ActionCreate:    "+",
		ActionConfigure: "~",
		ActionNoop:      "=",
		ActionUnknown:   "?",
		Action("weird"): "?",
	}
	for action, want := range cases {
		if got := action.Marker(); got != want {
			t.Errorf("Action(%q).Marker() = %q, want %q", action, got, want)
		}
	}
}

func TestSummarizeCounts(t *testing.T) {
	items := []Item{
		{Action: ActionCreate},
		{Action: ActionCreate},
		{Action: ActionConfigure},
		{Action: ActionNoop},
		{Action: ActionNoop},
		{Action: ActionNoop},
		{Action: ActionUnknown},
	}
	got := Summarize(items)
	want := Summary{Create: 2, Configure: 1, Noop: 3, Unknown: 1}
	if got != want {
		t.Fatalf("Summarize = %+v, want %+v", got, want)
	}
}

func TestNewResultComputesSummaryAndNeverNilItems(t *testing.T) {
	result := NewResult("fsid-1", true, nil)
	if result.Items == nil {
		t.Fatal("NewResult should never leave Items nil (JSON must serialize [] not null)")
	}
	if result.Summary != (Summary{}) {
		t.Fatalf("empty plan summary should be zero, got %+v", result.Summary)
	}

	result = NewResult("fsid-2", false, []Item{{Action: ActionCreate}, {Action: ActionNoop}})
	if result.Summary.Create != 1 || result.Summary.Noop != 1 {
		t.Fatalf("unexpected summary: %+v", result.Summary)
	}
	if result.TargetFSID != "fsid-2" || result.ClusterExists {
		t.Fatalf("unexpected result metadata: %+v", result)
	}
}

// rgwResourceItems returns the four RGW kinds declared in execution order, so breakdown ordering
// can be asserted against alphabetical scrambling.
func rgwResourceItems(action Action) []Item {
	return []Item{
		{Stage: StageResources, Provider: "rgw", Kind: "RGWAccount", Name: "RGW1", Action: action},
		{Stage: StageResources, Provider: "rgw", Kind: "RGWAccountUser", Name: "root", Action: action},
		{Stage: StageResources, Provider: "rgw", Kind: "RGWUser", Name: "standalone", Action: action},
		{Stage: StageResources, Provider: "rgw", Kind: "RGWBucket", Name: "data", Action: action},
	}
}

func TestBreakdownPreservesFirstSeenOrderAndCounts(t *testing.T) {
	// Items interleaved and out of canonical stage order on input.
	items := []Item{
		{Stage: StageResources, Provider: "rgw", Kind: "RGWBucket", Name: "b1", Action: ActionCreate},
		{Stage: StageHosts, Kind: "HostSpec", Name: "node1", Action: ActionNoop},
		{Stage: StageBootstrap, Kind: "ClusterSpec", Name: "fsid", Action: ActionCreate},
		{Stage: StageResources, Provider: "rgw", Kind: "RGWAccount", Name: "a1", Action: ActionCreate},
		{Stage: StageHosts, Kind: "HostSpec", Name: "node2", Action: ActionCreate},
		{Stage: StageResources, Provider: "rgw", Kind: "RGWBucket", Name: "b2", Action: ActionNoop},
	}
	breakdown := computeBreakdown(items)

	// Canonical stage order first (bootstrap, hosts, resources); within resources, first-seen
	// (RGWBucket before RGWAccount, because RGWBucket appeared first in the input).
	wantOrder := []string{"ClusterSpec", "HostSpec", "RGWBucket", "RGWAccount"}
	if len(breakdown) != len(wantOrder) {
		t.Fatalf("expected %d groups, got %d: %+v", len(wantOrder), len(breakdown), breakdown)
	}
	for i, want := range wantOrder {
		if breakdown[i].Kind != want {
			t.Fatalf("breakdown[%d].Kind = %q, want %q (full: %+v)", i, breakdown[i].Kind, want, breakdown)
		}
	}

	// HostSpec group: one create (node2), one noop (node1).
	host := breakdown[1]
	if host.Create != 1 || host.Noop != 1 {
		t.Fatalf("HostSpec counts = %+v, want create 1 / noop 1", host)
	}
	// RGWBucket group: one create (b1), one noop (b2).
	bucket := breakdown[2]
	if bucket.Create != 1 || bucket.Noop != 1 {
		t.Fatalf("RGWBucket counts = %+v, want create 1 / noop 1", bucket)
	}
}

func TestBreakdownRGWExecutionOrderPreserved(t *testing.T) {
	breakdown := computeBreakdown(rgwResourceItems(ActionCreate))
	want := []string{"RGWAccount", "RGWAccountUser", "RGWUser", "RGWBucket"}
	for i, kind := range want {
		if breakdown[i].Kind != kind {
			t.Fatalf("breakdown[%d] = %q, want %q (execution order must not be alphabetized)", i, breakdown[i].Kind, kind)
		}
	}
}

func TestCountCellRendersZeroAsDash(t *testing.T) {
	if countCell(0) != "-" {
		t.Errorf("countCell(0) = %q, want %q", countCell(0), "-")
	}
	if countCell(100) != "100" {
		t.Errorf("countCell(100) = %q, want %q", countCell(100), "100")
	}
}

func TestFormatTextHeaderMode(t *testing.T) {
	day0 := FormatText(NewResult("abc-123", false, rgwResourceItems(ActionCreate)), FormatOptions{})
	if !strings.Contains(day0, "Plan for cluster abc-123") {
		t.Errorf("missing cluster header:\n%s", day0)
	}
	if !strings.Contains(day0, "Mode: Day-0 bootstrap (no existing cluster found)") {
		t.Errorf("missing Day-0 mode line:\n%s", day0)
	}

	day2 := FormatText(NewResult("abc-123", true, rgwResourceItems(ActionNoop)), FormatOptions{})
	if !strings.Contains(day2, "Mode: existing cluster") {
		t.Errorf("missing existing-cluster mode line:\n%s", day2)
	}
}

func TestFormatTextCountTableColumns(t *testing.T) {
	// No unknowns: the UNKNOWN column must be absent.
	text := FormatText(NewResult("f", true, []Item{
		{Stage: StageHosts, Kind: "HostSpec", Name: "node1", Action: ActionCreate},
		{Stage: StageHosts, Kind: "HostSpec", Name: "node2", Action: ActionNoop},
	}), FormatOptions{})
	for _, want := range []string{"STAGE", "KIND", "CREATE", "CONFIGURE", "UNCHANGED"} {
		if !strings.Contains(text, want) {
			t.Errorf("count table missing column %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "UNKNOWN") {
		t.Errorf("UNKNOWN column must be absent when there are no unknowns:\n%s", text)
	}

	// With an unknown: the UNKNOWN column must appear.
	withUnknown := FormatText(NewResult("f", true, []Item{
		{Stage: StageResources, Provider: "rgw", Kind: "RGWUser", Name: "u", Action: ActionUnknown, Reason: "cephdecl-admin not yet bootstrapped (read-only plan)"},
	}), FormatOptions{})
	if !strings.Contains(withUnknown, "UNKNOWN") {
		t.Errorf("UNKNOWN column must appear when Summary.Unknown > 0:\n%s", withUnknown)
	}
}

func TestFormatTextCompactLargeSetTruncates(t *testing.T) {
	items := make([]Item, 0, 100)
	for i := 0; i < 100; i++ {
		items = append(items, Item{Stage: StageResources, Provider: "rgw", Kind: "RGWBucket", Name: fmt.Sprintf("bucket-%03d", i), Action: ActionCreate, Reason: "not found"})
	}
	text := FormatText(NewResult("f", false, items), FormatOptions{})

	if !strings.Contains(text, "... (+95 more)") {
		t.Errorf("expected truncation hint for 100 buckets at limit 5:\n%s", text)
	}
	// The high-level table must still report the full count of 100.
	if !strings.Contains(text, "100") {
		t.Errorf("count table should show 100:\n%s", text)
	}
	// Only the first 5 names are listed in the compact preview.
	if strings.Contains(text, "bucket-005") {
		t.Errorf("compact preview must stop at the limit (bucket-005 should be hidden):\n%s", text)
	}
	if !strings.Contains(text, "bucket-000") {
		t.Errorf("compact preview should list the first name:\n%s", text)
	}
	if !strings.Contains(text, verboseHint) {
		t.Errorf("truncated compact output should suggest --verbose:\n%s", text)
	}
	if !strings.Contains(text, "Plan: 100 to create, 0 to configure, 0 unchanged.") {
		t.Errorf("summary should report 100 creates:\n%s", text)
	}
}

func TestFormatTextDay0NeverRepeatsBoilerplateReason(t *testing.T) {
	items := []Item{
		{Stage: StageBootstrap, Kind: "ClusterSpec", Name: "fsid", Action: ActionCreate, Reason: "no existing cluster found"},
		{Stage: StageHosts, Kind: "HostSpec", Name: "node1", Action: ActionCreate, Reason: "cluster not yet bootstrapped"},
		{Stage: StageServices, Kind: "ServiceSpec", Name: "osd.all", Action: ActionCreate, Reason: "cluster not yet bootstrapped"},
	}
	result := NewResult("f", false, items)

	compact := FormatText(result, FormatOptions{})
	if strings.Contains(compact, "cluster not yet bootstrapped") {
		t.Errorf("compact Day-0 output must not repeat the boilerplate reason:\n%s", compact)
	}
	verbose := FormatText(result, FormatOptions{Verbose: true})
	if strings.Contains(verbose, "cluster not yet bootstrapped") {
		t.Errorf("verbose Day-0 output must not repeat the boilerplate reason on each line:\n%s", verbose)
	}
	// Verbose still lists the individual items.
	if !strings.Contains(verbose, "node1") || !strings.Contains(verbose, "osd.all") {
		t.Errorf("verbose output should list individual items:\n%s", verbose)
	}
}

func TestFormatTextLiveMixedHidesNoopAndSurfacesUnknownReason(t *testing.T) {
	items := []Item{
		{Stage: StageHosts, Kind: "HostSpec", Name: "node1", Action: ActionNoop, Reason: "already a cluster member"},
		{Stage: StageHosts, Kind: "HostSpec", Name: "node2", Action: ActionCreate, Reason: "not found"},
		{Stage: StageResources, Provider: "rgw", Kind: "RGWUser", Name: "ops", Action: ActionUnknown, Reason: "cephdecl-admin not yet bootstrapped (read-only plan)"},
	}
	text := FormatText(NewResult("f", true, items), FormatOptions{})

	if !strings.Contains(text, "Changes:") {
		t.Fatalf("expected a Changes section:\n%s", text)
	}
	// The noop host is counted in the table but never named in the compact body.
	if strings.Contains(text, "node1") {
		t.Errorf("noop item must not appear in compact output (only counted in UNCHANGED):\n%s", text)
	}
	if !strings.Contains(text, "node2") {
		t.Errorf("create item should be listed:\n%s", text)
	}
	// The unknown group surfaces its concise reason.
	if !strings.Contains(text, "cephdecl-admin") {
		t.Errorf("unknown group should surface its reason:\n%s", text)
	}
	if !strings.Contains(text, "Plan: 1 to create, 0 to configure, 1 unchanged, 1 unknown.") {
		t.Errorf("unexpected summary line:\n%s", text)
	}
}

func TestFormatTextAllUnchangedOmitsChanges(t *testing.T) {
	items := []Item{
		{Stage: StageHosts, Kind: "HostSpec", Name: "node1", Action: ActionNoop, Reason: "already a cluster member"},
		{Stage: StageResources, Provider: "rgw", Kind: "RGWUser", Name: "ops", Action: ActionNoop, Reason: "already exists (untouched)"},
	}
	text := FormatText(NewResult("f", true, items), FormatOptions{})

	if strings.Contains(text, "Changes:") {
		t.Errorf("all-unchanged plan should omit the Changes section:\n%s", text)
	}
	if !strings.Contains(text, "already exist") {
		t.Errorf("all-unchanged plan should note that everything exists:\n%s", text)
	}
	if !strings.Contains(text, "Plan: 0 to create, 0 to configure, 2 unchanged.") {
		t.Errorf("unexpected summary:\n%s", text)
	}
}

func TestFormatTextVerboseShowsItemsAndDetails(t *testing.T) {
	items := []Item{
		{Stage: StageResources, Provider: "rgw", Kind: "RGWBucket", Name: "data", Action: ActionCreate, Reason: "not found", Details: []string{"object_lock=GOVERNANCE (30d)"}},
		{Stage: StageResources, Provider: "rgw", Kind: "RGWUser", Name: "ops", Action: ActionUnknown, Reason: "cephdecl-admin not yet bootstrapped (read-only plan)"},
	}
	text := FormatText(NewResult("f", true, items), FormatOptions{Verbose: true})

	for _, want := range []string{
		"+ RGWBucket",
		"? RGWUser",
		"    object_lock=GOVERNANCE (30d)",
		"cephdecl-admin not yet bootstrapped",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("verbose output missing %q:\n%s", want, text)
		}
	}
}

func TestFormatJSONIncludesBreakdown(t *testing.T) {
	result := NewResult("abc-123", false, []Item{
		{Stage: StageBootstrap, Kind: "ClusterSpec", Name: "abc-123", Action: ActionCreate, Reason: "no existing cluster found"},
		{Stage: StageResources, Provider: "rgw", Kind: "RGWBucket", Name: "data", Action: ActionCreate, Reason: "cluster not yet bootstrapped", SourceFile: "buckets.yaml", DocIndex: 3, Details: []string{"owner=ops"}},
	})

	payload, err := FormatJSON(result)
	if err != nil {
		t.Fatalf("FormatJSON error: %v", err)
	}
	if !strings.Contains(string(payload), "\"breakdown\"") {
		t.Errorf("JSON must include the breakdown field:\n%s", payload)
	}

	var decoded Result
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("json unmarshal error: %v", err)
	}
	if decoded.TargetFSID != "abc-123" || decoded.ClusterExists {
		t.Fatalf("round-trip metadata mismatch: %+v", decoded)
	}
	if decoded.Summary.Create != 2 {
		t.Fatalf("round-trip summary mismatch: %+v", decoded.Summary)
	}
	if len(decoded.Items) != 2 || decoded.Items[1].DocIndex != 3 || decoded.Items[1].SourceFile != "buckets.yaml" {
		t.Fatalf("round-trip items mismatch: %+v", decoded.Items)
	}
	if len(decoded.Breakdown) != 2 {
		t.Fatalf("expected 2 breakdown groups, got %d: %+v", len(decoded.Breakdown), decoded.Breakdown)
	}
	if decoded.Breakdown[0].Kind != "ClusterSpec" || decoded.Breakdown[1].Kind != "RGWBucket" {
		t.Fatalf("breakdown order mismatch: %+v", decoded.Breakdown)
	}
	if decoded.Breakdown[1].Provider != "rgw" || decoded.Breakdown[1].Create != 1 {
		t.Fatalf("breakdown content mismatch: %+v", decoded.Breakdown[1])
	}

	// Empty plan still serializes items and breakdown as [] (not null).
	emptyPayload, err := FormatJSON(NewResult("f", true, nil))
	if err != nil {
		t.Fatalf("FormatJSON empty error: %v", err)
	}
	for _, want := range []string{"\"items\": []", "\"breakdown\": []"} {
		if !strings.Contains(string(emptyPayload), want) {
			t.Errorf("empty plan should serialize %s:\n%s", want, emptyPayload)
		}
	}
}
