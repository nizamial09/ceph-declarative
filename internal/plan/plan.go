// Package plan is the dependency-free (standard-library-only) model for the read-only
// `cephdecl plan` preview. It is a leaf package: internal/orchestrator, internal/resources,
// the concrete providers, and cmd/cephdecl all import it, so it must not import any of them.
//
// A plan is a flat, ordered list of Items — one per declared resource (ClusterSpec, HostSpec,
// ServiceSpec, or a provider-specific logical resource) — each tagged with the Action the next
// `cephdecl apply` would take. The model never carries secret values: Reason and Details are
// non-secret, human-readable notes only.
package plan

// Action is the classification of what `cephdecl apply` would do to one declared resource.
type Action string

const (
	// ActionCreate means the resource does not exist and will be created.
	ActionCreate Action = "create"
	// ActionConfigure means an additive sub-configuration will be applied to an existing
	// resource (e.g. updating an existing orchestrator spec). It is part of the model so
	// future providers can report additive reconciliation; v1 create-if-absent providers
	// (RGW) never emit it, because they leave existing objects untouched.
	ActionConfigure Action = "configure"
	// ActionNoop means the resource already exists and will be left untouched.
	ActionNoop Action = "noop"
	// ActionUnknown means live state cannot be inspected read-only without mutating the
	// cluster (e.g. a prerequisite credential or service is unavailable).
	ActionUnknown Action = "unknown"
)

// Marker returns the single-character glyph used for the action in text output.
func (a Action) Marker() string {
	switch a {
	case ActionCreate:
		return "+"
	case ActionConfigure:
		return "~"
	case ActionNoop:
		return "="
	case ActionUnknown:
		return "?"
	default:
		return "?"
	}
}

// Canonical stage names. Stage groups and orders items in text output; it is also surfaced
// verbatim in JSON.
const (
	StageBootstrap = "bootstrap"
	StageHosts     = "hosts"
	StageServices  = "services"
	StageResources = "resources"
)

// stageOrder is the fixed display order of stages. Items in any other (future) stage sort
// after these, in first-seen order.
var stageOrder = []string{StageBootstrap, StageHosts, StageServices, StageResources}

// Item is one planned change to a single declared resource.
type Item struct {
	Stage      string   `json:"stage"`
	Provider   string   `json:"provider,omitempty"`
	Kind       string   `json:"kind"`
	Name       string   `json:"name"`
	Action     Action   `json:"action"`
	Reason     string   `json:"reason,omitempty"`
	SourceFile string   `json:"source_file,omitempty"`
	DocIndex   int      `json:"doc_index,omitempty"`
	Details    []string `json:"details,omitempty"`
}

// Summary holds the per-action counts across a plan's Items.
type Summary struct {
	Create    int `json:"create"`
	Configure int `json:"configure"`
	Noop      int `json:"noop"`
	Unknown   int `json:"unknown"`
}

// KindSummary holds the per-action counts for a single (Stage, Provider, Kind) group. The
// breakdown of a plan is the ordered list of these, so a large plan renders as a compact count
// table instead of thousands of lines.
type KindSummary struct {
	Stage     string `json:"stage"`
	Provider  string `json:"provider,omitempty"`
	Kind      string `json:"kind"`
	Create    int    `json:"create"`
	Configure int    `json:"configure"`
	Noop      int    `json:"noop"`
	Unknown   int    `json:"unknown"`
}

// Result is the full outcome of a plan: the target cluster, whether it already exists, the
// ordered items, the computed overall summary, and the per-kind breakdown.
type Result struct {
	TargetFSID    string        `json:"target_fsid"`
	ClusterExists bool          `json:"cluster_exists"`
	Items         []Item        `json:"items"`
	Summary       Summary       `json:"summary"`
	Breakdown     []KindSummary `json:"breakdown"`
}

// NewResult builds a Result from the given items, computing the Summary and per-kind Breakdown
// deterministically. The items are stored as-is (callers are responsible for ordering); neither
// Summarize nor the breakdown reorders them.
func NewResult(targetFSID string, clusterExists bool, items []Item) *Result {
	if items == nil {
		items = []Item{}
	}
	return &Result{
		TargetFSID:    targetFSID,
		ClusterExists: clusterExists,
		Items:         items,
		Summary:       Summarize(items),
		Breakdown:     computeBreakdown(items),
	}
}

// Summarize counts actions across items deterministically.
func Summarize(items []Item) Summary {
	var summary Summary
	for _, item := range items {
		switch item.Action {
		case ActionCreate:
			summary.Create++
		case ActionConfigure:
			summary.Configure++
		case ActionNoop:
			summary.Noop++
		case ActionUnknown:
			summary.Unknown++
		}
	}
	return summary
}

// computeBreakdown groups items into per-(Stage, Provider, Kind) counts. Stages are visited in
// canonical order (bootstrap, hosts, services, resources, then any others first-seen), and within
// each stage the (Provider, Kind) groups preserve first-seen order, so the breakdown mirrors
// execution order (e.g. RGWAccount → RGWAccountUser → RGWUser → RGWBucket) rather than sorting it.
func computeBreakdown(items []Item) []KindSummary {
	type groupKey struct{ stage, provider, kind string }
	indexByKey := make(map[groupKey]int)
	breakdown := []KindSummary{}

	for _, stage := range orderedStages(items) {
		for _, item := range items {
			if item.Stage != stage {
				continue
			}
			key := groupKey{item.Stage, item.Provider, item.Kind}
			index, found := indexByKey[key]
			if !found {
				index = len(breakdown)
				indexByKey[key] = index
				breakdown = append(breakdown, KindSummary{Stage: item.Stage, Provider: item.Provider, Kind: item.Kind})
			}
			switch item.Action {
			case ActionCreate:
				breakdown[index].Create++
			case ActionConfigure:
				breakdown[index].Configure++
			case ActionNoop:
				breakdown[index].Noop++
			case ActionUnknown:
				breakdown[index].Unknown++
			}
		}
	}
	return breakdown
}
