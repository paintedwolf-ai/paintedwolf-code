package recall

import (
	"context"
	"maps"
)

// RecordPolicyInput describes effective recall and legacy reader grants/denies
// from profiles, overlays, Ask mode, rootless posture, and workflow surfaces.
type RecordPolicyInput struct {
	// RecallAllowed reports whether general recall (query/history/widen) is granted.
	RecallAllowed bool
	// RecallExplicitlyDenied honors an explicit deny on the entire recall successor.
	RecallExplicitlyDenied bool
	// OperationGrants maps legacy operation names (e.g. source_history, held_result,
	// command_output, scan_query) to whether the profile/overlay grants them.
	OperationGrants map[string]bool
	// OperationDenies maps explicitly denied legacy operation names. Explicit denies
	// always migrate conservatively and override generic recall grants.
	OperationDenies map[string]bool
	// ViewGrants maps direct record view grants (e.g. "source.history").
	ViewGrants map[string]bool
	// ViewDenies maps direct record view denies.
	ViewDenies map[string]bool
}

// RecordSurfaceDecision is the effective per-view reach and recall projection
// derived from RecordPolicyInput and a RecordRegistry.
type RecordSurfaceDecision struct {
	OfferRecall          bool
	RecordOnly           bool
	EvidenceQueryAllowed bool
	HistoryAllowed       bool
	WidenAllowed         bool
	AuthorizedViews      map[string]bool
	DeniedViews          map[string]string
}

// ResolveRecordSurface computes effective per-view reach and whether recall
// should be projected in full or record-only form. This contract is driven by
// ViewSpec.Operation so CT06 (job.output/terminal.output) and CT10 (scan.*)
// automatically inherit the same deny migration and record-only rules.
func ResolveRecordSurface(reg *RecordRegistry, in RecordPolicyInput) RecordSurfaceDecision {
	decision := RecordSurfaceDecision{
		AuthorizedViews: make(map[string]bool),
		DeniedViews:     make(map[string]string),
	}
	if reg == nil {
		return decision
	}
	viewOps := reg.RegisteredViewOperations()
	if in.RecallExplicitlyDenied {
		for view := range viewOps {
			decision.DeniedViews[view] = "recall_explicitly_denied"
		}
		return decision
	}

	for view, op := range viewOps {
		if in.ViewDenies[view] {
			decision.DeniedViews[view] = "view_explicitly_denied"
			continue
		}
		if op != "" && in.OperationDenies[op] {
			decision.DeniedViews[view] = "legacy_operation_denied"
			continue
		}
		if in.ViewGrants[view] || (op != "" && in.OperationGrants[op]) {
			decision.AuthorizedViews[view] = true
			continue
		}
		decision.DeniedViews[view] = "operation_not_granted"
	}

	if in.RecallAllowed {
		decision.OfferRecall = true
		decision.RecordOnly = false
		decision.EvidenceQueryAllowed = true
		decision.HistoryAllowed = true
		decision.WidenAllowed = true
		return decision
	}

	if len(decision.AuthorizedViews) > 0 {
		decision.OfferRecall = true
		decision.RecordOnly = true
		decision.EvidenceQueryAllowed = false
		decision.HistoryAllowed = false
		decision.WidenAllowed = false
	}
	return decision
}

// Authorizer returns a fail-closed RecordAuthorizer backed by the decision's
// snapshot of authorized views.
func (d RecordSurfaceDecision) Authorizer() RecordAuthorizer {
	allowed := maps.Clone(d.AuthorizedViews)
	return func(_ context.Context, _ Caller, view string) bool {
		return allowed[view]
	}
}

// ProjectRecordOnlySchema narrows a recall tool schema to record-only mode by
// retaining only the closed record property and removing query, history,
// window, widen, and limit.
func ProjectRecordOnlySchema(schema map[string]any) map[string]any {
	if schema == nil {
		return map[string]any{"type": "object"}
	}
	props, _ := schema["properties"].(map[string]any)
	recProp, hasRecord := props["record"]
	outProps := map[string]any{}
	if hasRecord {
		outProps["record"] = recProp
	}
	return map[string]any{
		"type":                 "object",
		"properties":           outProps,
		"required":             []any{"record"},
		"additionalProperties": false,
	}
}
