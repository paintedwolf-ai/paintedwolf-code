package toolapi

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/bundledhint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func (out ScanPackToolResult) guidance(ctx context.Context, full bool) string {
	if out.Withheld || out.DetailsUnavailable {
		return ""
	}
	incomplete := packHasIncompleteCoverage(out.PerScan) || len(out.UncoveredRoots) > 0 ||
		(out.PassID != "" && out.CoverageStatus != api.ScanCoverageComplete)
	facts := map[string]any{
		"scan_active":       out.Status.IsActive(),
		"scan_wait_ended":   out.WaitTimedOut,
		"scan_failed":       out.Status == api.CodeScanStatusFailed,
		"scan_has_findings": out.FindingsCount > 0,
		"scan_uncovered":    len(out.UncoveredRoots) > 0,
		"scan_incomplete":   incomplete,
		"scan_not_started": slices.ContainsFunc(out.PerScan, func(row ScanPackPerScan) bool {
			return row.PassPhase == api.FullPassMemberNotStarted
		}),
	}
	wait, read := out.nextCalls(ctx, full, incomplete)
	if wait.Tool != "" {
		facts["scan_wait"] = wait.Text()
	}
	if read.Tool != "" {
		facts["scan_read"] = read.Text()
	}
	return bundledhint.Message(ctx, policycode.ScanReceipt.String(), facts)
}

func (out ScanPackToolResult) nextCalls(ctx context.Context, full, incomplete bool) (wait, read toolreach.Call) {
	reach := toolreach.FromContext(ctx)
	if out.Status.IsActive() {
		kind := string(api.WatchConditionKindScanDone)
		if reach.Status(toolcontract.ToolWait) == toolreach.Callable && reach.AcceptsEnumValue(toolcontract.ToolWait, "conditions.kind", kind) {
			wait = toolreach.Call{Tool: toolcontract.ToolWait, Args: map[string]any{"conditions": []any{map[string]any{"kind": kind}}}}
		}
	}
	diagnostic := out.Status != api.CodeScanStatusComplete || incomplete
	if (diagnostic && full && !out.Status.IsActive()) || (!diagnostic && out.FindingsCount == 0) {
		return wait, read
	}
	for _, tool := range toolcontract.ScanInspectionTools() {
		if reach.Status(tool) != toolreach.Callable {
			continue
		}
		args := map[string]any{}
		if diagnostic {
			if !reach.AcceptsEnumValue(tool, "view", "full") {
				continue
			}
			args["view"] = "full"
		} else if !reach.AcceptsEnumValue(tool, "view", "findings") {
			continue
		}
		if diagnostic && out.PassID != "" && reach.AcceptsField(tool, "pass_id") {
			args["pass_id"] = out.PassID
		} else if len(out.ScanIDs) > 0 && reach.AcceptsField(tool, "scan_ids") {
			args["scan_ids"] = out.ScanIDs
		} else {
			continue
		}
		call := toolreach.Call{Tool: tool, Args: args}
		if _, ok := reach.Sequence(ctx, call); ok {
			return wait, call
		}
	}
	return wait, read
}
