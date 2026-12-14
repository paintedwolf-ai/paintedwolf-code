package sandbox

import (
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// legacyRecallReaderViews maps retired/converted standalone reader tool names
// to their successor recall record view names.
var legacyRecallReaderViews = map[string]string{
	"held_result":    "held.call",
	"source_history": "source.history",
	"worker_history": "worker.history",
	"read_findings":  "shared.findings",
	"read_review":    "workflow.review",
	"scan_list":      "scan.list",
	"scan_summary":   "scan.summary",
	"scan_query":     "scan.findings",
	"scan_compare":   "scan.compare",
}

// LegacyRecallReaderView returns the successor recall record view name for a
// legacy standalone reader tool name, if any.
func LegacyRecallReaderView(toolName string) (string, bool) {
	view, ok := legacyRecallReaderViews[strings.TrimSpace(toolName)]
	return view, ok
}

// IsKnownRecallView reports whether view is a declared recall record view.
func IsKnownRecallView(view string) bool {
	view = strings.TrimSpace(view)
	for _, known := range legacyRecallReaderViews {
		if known == view {
			return true
		}
	}
	return false
}

// RecallViewAllowed reports whether this profile authorizes the named recall
// record view, honoring whole-successor denial, explicit view denies, and
// legacy wildcard denies conservatively.
func (p ToolProfile) RecallViewAllowed(view string) bool {
	view = strings.TrimSpace(view)
	if view == "" || p.ToolDenied("recall") {
		return false
	}
	if p.RecallViewDenies[view] {
		return false
	}
	for legacy, mapped := range legacyRecallReaderViews {
		if mapped == view && p.ToolDenied(legacy) {
			return false
		}
	}
	return p.RecallViewGrants[view]
}

// RecallRecordOnlyProjection reports whether this profile should project recall
// in record-only mode (authorizing only translated record views while keeping
// generic query, history, and widen unavailable).
func (p ToolProfile) RecallRecordOnlyProjection() bool {
	if !p.RecallRecordOnly || p.ToolDenied("recall") {
		return false
	}
	for view, granted := range p.RecallViewGrants {
		if granted && p.RecallViewAllowed(view) {
			return true
		}
	}
	return false
}

// RecallGeneralAllowed reports whether this profile grants full general recall
// (evidence query, history, and widen) rather than record-only projection.
func (p ToolProfile) RecallGeneralAllowed() bool {
	return p.ToolAllowed("recall") && !p.RecallRecordOnly
}

func isLiveTool(name string) bool {
	_, live := toolcontract.Lookup(name)
	return live
}

// KnownRecallViewOperations returns the view -> host operation map derived
// from legacyRecallReaderViews (plus non-legacy recall views) without importing
// internal/recall.
func KnownRecallViewOperations() map[string]string {
	out := make(map[string]string, len(legacyRecallReaderViews)+2)
	for op, view := range legacyRecallReaderViews {
		out[view] = op
	}
	out["job.output"] = "command_output"
	out["terminal.output"] = "terminal_read"
	return out
}

func applyLegacyRecallCompatibility(
	rawTools map[string]ToolMode,
	rawDenies []string,
	explicitViews []string,
	explicitDenyViews []string,
	liveCheck func(string) bool,
) (
	tools map[string]bool,
	sticky map[string]bool,
	deferred map[string]bool,
	denies []string,
	viewGrants map[string]bool,
	viewDenies map[string]bool,
	recordOnly bool,
) {
	tools = make(map[string]bool, len(rawTools))
	_, generalRecallGranted := rawTools["recall"]
	viewSticky := make(map[string]bool)

	for name, mode := range rawTools {
		view, isLegacy := LegacyRecallReaderView(name)
		if isLegacy {
			if viewGrants == nil {
				viewGrants = make(map[string]bool)
			}
			viewGrants[view] = true
			if mode.Sticky {
				viewSticky[view] = true
			}
			if !liveCheck(name) {
				continue
			}
		}
		tools[name] = true
		if mode.Sticky {
			if sticky == nil {
				sticky = make(map[string]bool)
			}
			sticky[name] = true
		} else {
			if deferred == nil {
				deferred = make(map[string]bool)
			}
			deferred[name] = true
		}
	}

	for _, rawView := range explicitViews {
		view := strings.TrimSpace(rawView)
		if !IsKnownRecallView(view) {
			continue
		}
		if viewGrants == nil {
			viewGrants = make(map[string]bool)
		}
		viewGrants[view] = true
		viewSticky[view] = true
	}

	recallDenied := false
	for _, pattern := range rawDenies {
		if matchToolPattern(pattern, "recall") {
			recallDenied = true
		}
		if view, isLegacy := LegacyRecallReaderView(pattern); isLegacy {
			if viewDenies == nil {
				viewDenies = make(map[string]bool)
			}
			viewDenies[view] = true
			delete(viewGrants, view)
			delete(viewSticky, view)
			if !liveCheck(pattern) {
				continue
			}
		} else if strings.Contains(pattern, "*") {
			for legacyName, view := range legacyRecallReaderViews {
				if matchToolPattern(pattern, legacyName) {
					if viewDenies == nil {
						viewDenies = make(map[string]bool)
					}
					viewDenies[view] = true
					delete(viewGrants, view)
					delete(viewSticky, view)
				}
			}
		}
		denies = append(denies, pattern)
	}

	for _, rawView := range explicitDenyViews {
		view := strings.TrimSpace(rawView)
		if view == "" {
			continue
		}
		if viewDenies == nil {
			viewDenies = make(map[string]bool)
		}
		viewDenies[view] = true
		delete(viewGrants, view)
		delete(viewSticky, view)
	}

	if recallDenied {
		// Whole-successor denial overrides all translated legacy view grants.
		viewGrants = nil
		recordOnly = false
		return tools, sticky, deferred, denies, viewGrants, viewDenies, recordOnly
	}

	if !generalRecallGranted && len(viewGrants) > 0 {
		// Restricted profile grants one or more surviving legacy readers without
		// general recall: offer recall in record-only projection only. Stickiness
		// is computed strictly from surviving (non-denied) views.
		recordOnly = true
		tools["recall"] = true
		hasSurvivingSticky := false
		for view := range viewGrants {
			if viewSticky[view] {
				hasSurvivingSticky = true
				break
			}
		}
		if hasSurvivingSticky {
			if sticky == nil {
				sticky = make(map[string]bool)
			}
			sticky["recall"] = true
		} else {
			if deferred == nil {
				deferred = make(map[string]bool)
			}
			deferred["recall"] = true
		}
	}
	return tools, sticky, deferred, denies, viewGrants, viewDenies, recordOnly
}
