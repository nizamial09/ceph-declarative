package plan

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// defaultPreviewLimit is how many resource names a compact change group lists before collapsing
// the remainder into a "... (+N more)" hint.
const defaultPreviewLimit = 5

// verboseHint is printed in compact mode whenever detail was folded away (truncated groups,
// omitted per-item details, or noop items counted only in the table).
const verboseHint = "Run with --verbose (-v) to inspect individual resources and details."

// FormatOptions controls text rendering. The zero value is the compact default (PreviewLimit
// falls back to defaultPreviewLimit).
type FormatOptions struct {
	// Verbose lists every individual item with its details instead of the compact summary.
	Verbose bool
	// PreviewLimit caps how many resource names a compact change group lists; <= 0 means the
	// default.
	PreviewLimit int
}

// boilerplateReasons are the standard create/noop reasons the action marker already conveys, so
// they are never repeated per line or appended to a compact group.
var boilerplateReasons = map[string]bool{
	"cluster not yet bootstrapped": true,
	"no existing cluster found":    true,
	"not found":                    true,
	"already exists (untouched)":   true,
	"already exists":               true,
	"already a cluster member":     true,
}

// FormatJSON serializes the result as indented JSON for scripting, CI, or Provisioner API
// consumption (including the per-kind breakdown). The byte slice has no trailing newline.
func FormatJSON(result *Result) ([]byte, error) {
	return json.MarshalIndent(result, "", "  ")
}

// FormatText renders the plan as human-readable terminal output: a header, a high-level per-kind
// count table, then either a compact Changes section (default) or a full per-item listing
// (verbose), followed by a one-line summary and a read-only footer.
func FormatText(result *Result, opts FormatOptions) string {
	previewLimit := opts.PreviewLimit
	if previewLimit <= 0 {
		previewLimit = defaultPreviewLimit
	}

	var builder strings.Builder
	writeHeader(&builder, result)
	writeCountTable(&builder, result)

	hintNeeded := false
	if opts.Verbose {
		writeVerboseListing(&builder, result)
	} else {
		hintNeeded = writeCompactChanges(&builder, result, previewLimit)
	}

	builder.WriteString(summaryLine(result.Summary))
	builder.WriteString("\n")
	if hintNeeded {
		builder.WriteString(verboseHint)
		builder.WriteString("\n")
	}
	builder.WriteString("No changes were made.\n")
	return builder.String()
}

// writeHeader writes the cluster and mode lines.
func writeHeader(builder *strings.Builder, result *Result) {
	fmt.Fprintf(builder, "Plan for cluster %s\n", result.TargetFSID)
	if result.ClusterExists {
		builder.WriteString("Mode: existing cluster\n")
	} else {
		builder.WriteString("Mode: Day-0 bootstrap (no existing cluster found)\n")
	}
	builder.WriteString("\n")
}

// writeCountTable writes the high-level per-kind count table. The UNKNOWN column appears only when
// the plan has any unknown resources. Counts are right-aligned and a zero is shown as "-".
func writeCountTable(builder *strings.Builder, result *Result) {
	if len(result.Breakdown) == 0 {
		return
	}
	showUnknown := result.Summary.Unknown > 0

	headers := []string{"STAGE", "KIND", "CREATE", "CONFIGURE", "UNCHANGED"}
	rightAligned := []bool{false, false, true, true, true}
	if showUnknown {
		headers = append(headers, "UNKNOWN")
		rightAligned = append(rightAligned, true)
	}

	rows := make([][]string, 0, len(result.Breakdown))
	for _, group := range result.Breakdown {
		row := []string{
			group.Stage,
			group.Kind,
			countCell(group.Create),
			countCell(group.Configure),
			countCell(group.Noop),
		}
		if showUnknown {
			row = append(row, countCell(group.Unknown))
		}
		rows = append(rows, row)
	}

	writeAlignedRows(builder, headers, rows, rightAligned)
	builder.WriteString("\n")
}

// writeCompactChanges writes the Changes section: actionable items only (create/configure/unknown),
// grouped by (stage, action, kind) in first-seen order, each a single aligned line previewing up to
// previewLimit names. It returns whether the verbose hint should be shown.
func writeCompactChanges(builder *strings.Builder, result *Result, previewLimit int) bool {
	groups := actionableGroups(result.Items)

	if len(groups) == 0 {
		if result.Summary.Noop > 0 {
			fmt.Fprintf(builder, "All %d declared resources already exist — nothing to change.\n\n", result.Summary.Noop)
		}
		return detailWasFolded(result, false)
	}

	builder.WriteString("Changes:\n")

	labelWidth, kindWidth := 0, 0
	for _, group := range groups {
		if label := string(group.action); len(label) > labelWidth {
			labelWidth = len(label)
		}
		if len(group.kind) > kindWidth {
			kindWidth = len(group.kind)
		}
	}

	truncated := false
	for _, group := range groups {
		names, more := previewNames(group.names, previewLimit)
		if more > 0 {
			truncated = true
			names = fmt.Sprintf("%s, ... (+%d more)", names, more)
		}
		line := fmt.Sprintf("  %-*s  %-*s  %s", labelWidth, string(group.action), kindWidth, group.kind, names)
		if reason := joinReasons(group.reasons); reason != "" {
			line += " — " + reason
		}
		builder.WriteString(strings.TrimRight(line, " "))
		builder.WriteString("\n")
	}
	builder.WriteString("\n")

	return detailWasFolded(result, truncated)
}

// writeVerboseListing writes every item grouped by stage, with action markers, indented details,
// and a reason only when it adds information beyond the marker (unknown/configure/custom reasons;
// never the boilerplate Day-0 "cluster not yet bootstrapped").
func writeVerboseListing(builder *strings.Builder, result *Result) {
	kindWidth, nameWidth := columnWidths(result.Items)

	for _, stage := range orderedStages(result.Items) {
		stageItems := itemsForStage(result.Items, stage)
		if len(stageItems) == 0 {
			continue
		}
		fmt.Fprintf(builder, "%s\n", stage)
		for _, item := range stageItems {
			line := fmt.Sprintf("  %s %-*s  %-*s", item.Action.Marker(), kindWidth, item.Kind, nameWidth, item.Name)
			if reason := informativeReason(item); reason != "" {
				line += "  " + reason
			}
			builder.WriteString(strings.TrimRight(line, " "))
			builder.WriteString("\n")
			for _, detail := range item.Details {
				fmt.Fprintf(builder, "      %s\n", detail)
			}
		}
		builder.WriteString("\n")
	}
}

// changeGroup accumulates the actionable items sharing one (stage, action, kind) in first-seen
// order.
type changeGroup struct {
	stage   string
	action  Action
	kind    string
	names   []string
	reasons []string
}

// actionableGroups groups actionable items (create/configure/unknown; noop is excluded, being
// already reflected in the count table) by (stage, action, kind) in first-seen order. Informative
// (non-boilerplate) reasons are collected, deduplicated, only for unknown and configure groups.
func actionableGroups(items []Item) []changeGroup {
	type groupKey struct {
		stage  string
		action Action
		kind   string
	}
	indexByKey := make(map[groupKey]int)
	var groups []changeGroup

	for _, item := range items {
		if item.Action == ActionNoop {
			continue
		}
		key := groupKey{item.Stage, item.Action, item.Kind}
		index, found := indexByKey[key]
		if !found {
			index = len(groups)
			indexByKey[key] = index
			groups = append(groups, changeGroup{stage: item.Stage, action: item.Action, kind: item.Kind})
		}
		groups[index].names = append(groups[index].names, item.Name)
		if item.Action == ActionUnknown || item.Action == ActionConfigure {
			if reason := informativeReason(item); reason != "" && !containsString(groups[index].reasons, reason) {
				groups[index].reasons = append(groups[index].reasons, reason)
			}
		}
	}
	return groups
}

// detailWasFolded reports whether compact rendering hid information the operator might want: a
// truncated group, any per-item details, or any noop folded into the count table.
func detailWasFolded(result *Result, truncated bool) bool {
	if truncated || result.Summary.Noop > 0 {
		return true
	}
	for _, item := range result.Items {
		if len(item.Details) > 0 {
			return true
		}
	}
	return false
}

// summaryLine renders the one-line plan summary. The unknown count is appended only when any
// resource could not be inspected read-only.
func summaryLine(summary Summary) string {
	line := fmt.Sprintf("Plan: %d to create, %d to configure, %d unchanged",
		summary.Create, summary.Configure, summary.Noop)
	if summary.Unknown > 0 {
		line += fmt.Sprintf(", %d unknown", summary.Unknown)
	}
	return line + "."
}

// countCell renders a count for the table: a zero becomes "-" so non-zero counts stand out.
func countCell(count int) string {
	if count == 0 {
		return "-"
	}
	return strconv.Itoa(count)
}

// previewNames returns the first previewLimit names joined by ", " and the count of any remainder.
func previewNames(names []string, previewLimit int) (string, int) {
	if len(names) <= previewLimit {
		return strings.Join(names, ", "), 0
	}
	return strings.Join(names[:previewLimit], ", "), len(names) - previewLimit
}

// joinReasons joins deduplicated reasons concisely.
func joinReasons(reasons []string) string {
	return strings.Join(reasons, "; ")
}

// informativeReason returns the item's reason when it adds information beyond the action marker,
// or "" when it is empty or a boilerplate reason.
func informativeReason(item Item) string {
	reason := strings.TrimSpace(item.Reason)
	if reason == "" || boilerplateReasons[reason] {
		return ""
	}
	return reason
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// writeAlignedRows writes a header row and data rows with per-column alignment (rightAligned[i]
// right-justifies column i, otherwise it is left-justified), indented two spaces.
func writeAlignedRows(builder *strings.Builder, headers []string, rows [][]string, rightAligned []bool) {
	widths := make([]int, len(headers))
	for i, header := range headers {
		widths[i] = len(header)
	}
	for _, row := range rows {
		for i, cell := range row {
			if len(cell) > widths[i] {
				widths[i] = len(cell)
			}
		}
	}

	writeRow := func(cells []string) {
		parts := make([]string, len(cells))
		for i, cell := range cells {
			if rightAligned[i] {
				parts[i] = fmt.Sprintf("%*s", widths[i], cell)
			} else {
				parts[i] = fmt.Sprintf("%-*s", widths[i], cell)
			}
		}
		builder.WriteString("  ")
		builder.WriteString(strings.TrimRight(strings.Join(parts, "  "), " "))
		builder.WriteString("\n")
	}

	writeRow(headers)
	for _, row := range rows {
		writeRow(row)
	}
}

// columnWidths computes the alignment widths for the kind and name columns across all items.
func columnWidths(items []Item) (kindWidth, nameWidth int) {
	for _, item := range items {
		if len(item.Kind) > kindWidth {
			kindWidth = len(item.Kind)
		}
		if len(item.Name) > nameWidth {
			nameWidth = len(item.Name)
		}
	}
	return kindWidth, nameWidth
}

// orderedStages returns the stages present in items, canonical ones first (in stageOrder),
// then any others in first-seen order.
func orderedStages(items []Item) []string {
	seen := make(map[string]bool)
	var ordered []string
	for _, stage := range stageOrder {
		if stageHasItems(items, stage) {
			ordered = append(ordered, stage)
			seen[stage] = true
		}
	}
	for _, item := range items {
		if !seen[item.Stage] {
			seen[item.Stage] = true
			ordered = append(ordered, item.Stage)
		}
	}
	return ordered
}

func stageHasItems(items []Item, stage string) bool {
	for _, item := range items {
		if item.Stage == stage {
			return true
		}
	}
	return false
}

// itemsForStage returns the items belonging to one stage, preserving their order.
func itemsForStage(items []Item, stage string) []Item {
	var out []Item
	for _, item := range items {
		if item.Stage == stage {
			out = append(out, item)
		}
	}
	return out
}
