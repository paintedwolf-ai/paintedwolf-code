package native

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// writeScopeReject maps profile write-scope failures to WRITE_SCOPE_DENIED, or
// COORDINATOR_ORCHESTRATE_WRITE_DENIED on orchestrate-family coordinator surfaces.
// Coordinator profile errors on non-orchestrate surfaces stay raw for ScopeObservation.
func writeScopeReject(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, path, profileID, tool string, err error) error {
	return mapWriteScopeDenied(ctx, boundary, tctx.Turn, path, profileID, tool, err, false)
}

// ProgramWriteScopeReject preserves a typed denial when a command child settles
// inside the program instead of returning its scope error to the tool executor.
func ProgramWriteScopeReject(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, profileID, tool string, err error) error {
	return mapWriteScopeDenied(ctx, boundary, tctx.Turn, "", profileID, tool, err, true)
}

func coordinatorOrchestrateWriteDenied(turn tools.InvocationTurn, path, profileID, tool string) *toolrejection.ToolReject {
	data := map[string]any{
		"tool":                tool,
		"profile":             profileID,
		"turn_surface":        strings.TrimSpace(turn.TurnSurfaceID),
		"workers_in_flight":   turn.WorkersInFlight,
		"results_pending":     turn.ResultsPending,
		"direct_work_returns": turn.DirectWorkReturns,
	}
	if path != "" {
		data["path"] = path
	}
	return &toolrejection.ToolReject{
		Code: policycode.CoordinatorOrchestrateWriteDenied,
		Data: data,
	}
}

func mapWriteScopeDenied(ctx context.Context, boundary *sandbox.Boundary, turn tools.InvocationTurn, path, profileID, tool string, err error, mapCoordinator bool) error {
	if err == nil {
		return nil
	}
	if !mapCoordinator && errors.Is(err, sandbox.ErrPathEscape) {
		return &toolrejection.ToolReject{Code: policycode.SurveyPathEscape, Data: map[string]any{"path": path, "reason": err.Error()}}
	}
	isOrchestrateCoord := profileID == coordinatorProfileID && surfacecatalog.ExecutionMode(turn.TurnSurfaceID) == surfacecatalog.ExecutionModeOrchestrate
	if !mapCoordinator && profileID == coordinatorProfileID && !isOrchestrateCoord {
		return err
	}
	var scopeErr *sandbox.ScopeError
	if !errors.As(err, &scopeErr) || scopeErr.Kind != sandbox.ScopeWrite {
		return err
	}
	if path == "" {
		path = scopeErr.Path
	}
	if isOrchestrateCoord {
		return coordinatorOrchestrateWriteDenied(turn, path, profileID, tool)
	}
	var globs []string
	if boundary != nil {
		if scopeErr.Profile == toolcontract.CoordinatorProductWriteScope {
			globs = boundary.NamedWriteGlobs(scopeErr.Profile)
		} else {
			globs = boundary.WriteGlobsForProfile(ctx, profileID)
		}
	}
	if profileID == "" {
		profileID = toolprofiles.DefaultToolProfileID
	}
	data := map[string]any{
		"path":           path,
		"tool":           tool,
		"profile":        profileID,
		"patterns_list":  formatGlobsMarkdown(globs),
		"patterns_count": len(globs),
	}
	return &toolrejection.ToolReject{
		Code: policycode.WriteScopeDenied,
		Data: data,
	}
}

// formatGlobsMarkdown renders write-scope globs as a markdown bullet list.
func formatGlobsMarkdown(globs []string) string {
	var b strings.Builder
	for _, g := range globs {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		fmt.Fprintf(&b, "- `%s`\n", g)
	}
	return strings.TrimRight(b.String(), "\n")
}
