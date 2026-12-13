package command

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

const coordinatorProfileID = "coordinator"

func assertProfileWriteScope(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, path, tool string) error {
	if boundary == nil {
		return nil
	}
	resolved, err := projectpaths.ResolveWrite(ctx, nil, tctx, path)
	if err != nil {
		return err
	}
	return assertResolvedProfileWriteScope(ctx, boundary, tctx, resolved, path, tool)
}

func assertResolvedProfileWriteScope(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, resolved projectpaths.Resolved, path, tool string) error {
	if boundary == nil {
		return nil
	}
	profile := tctx.ProfileID()
	projectDir, scopeRel := workerWriteScopeDir(tctx, resolved)
	if profile == coordinatorProfileID && surface.SurfaceAdmitsProductWrites(tctx.Turn.TurnSurfaceID) {
		if progress.IsShadowBoardPath(path) {
			return &toolrejection.ToolReject{
				Code: policycode.CoordinatorProgressShadowBoard,
				Data: map[string]any{
					"path": path,
					"tool": tool,
				},
			}
		}
		if err := boundary.AssertPathAllowed(ctx, projectDir, scopeRel, sandbox.PathOpWrite); err != nil {
			return err
		}
		return boundary.AssertNamedWriteScope(
			ctx,
			projectDir,
			scopeRel,
			toolcontract.CoordinatorProductWriteScope,
		)
	}
	return boundary.AssertWriteScope(
		ctx,
		projectDir,
		scopeRel,
		profile,
	)
}

func workerWriteScopeDir(tctx tools.ToolContext, resolved projectpaths.Resolved) (projectDir, scopeRel string) {
	if branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot); branch != "" {
		projectDir = branch
		if canon, err := filepath.EvalSymlinks(branch); err == nil {
			projectDir = canon
		}
		scopeRel = resolved.ScopeRel
		return projectDir, scopeRel
	}
	return resolved.Root.Path, resolved.ScopeRel
}

func isOrchestrateCoordinatorTurn(profileID, turnSurfaceID string) bool {
	return profileID == coordinatorProfileID && surfacecatalog.ExecutionMode(turnSurfaceID) == surfacecatalog.ExecutionModeOrchestrate
}

func orchestrateCommandWriteDenied(turn tools.InvocationTurn, path, profileID, tool, kind string) *toolrejection.ToolReject {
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
	if kind != "" {
		data["kind"] = kind
	}
	return &toolrejection.ToolReject{
		Code: policycode.CoordinatorOrchestrateWriteDenied,
		Data: data,
	}
}

func normalizeOrchestrateProgramReject(tctx tools.ToolContext, reject *toolrejection.ToolReject) *toolrejection.ToolReject {
	if mapped := mapOrchestrateCommandEffectReject(tctx, reject); mapped != nil {
		return mapped
	}
	return reject
}

func normalizeOrchestrateProgramCause(tctx tools.ToolContext, cause error) (*toolrejection.ToolReject, error) {
	reject := toolrejection.AsToolReject(cause)
	if mapped := mapOrchestrateCommandEffectReject(tctx, reject); mapped != nil {
		return mapped, mapped
	}
	return reject, cause
}

func mapOrchestrateCommandEffectReject(tctx tools.ToolContext, reject *toolrejection.ToolReject) *toolrejection.ToolReject {
	if reject == nil || (reject.Code != policycode.CommandEffectNotAllowed && reject.Code != policycode.CoordinatorOrchestrateWriteDenied) {
		return nil
	}
	if !isOrchestrateCoordinatorTurn(tctx.ProfileID(), tctx.Turn.TurnSurfaceID) {
		return nil
	}
	clone := *reject
	clone.Code = policycode.CoordinatorOrchestrateWriteDenied
	clone.Data = maps.Clone(reject.Data)
	if clone.Data == nil {
		clone.Data = map[string]any{}
	}
	clone.Data["profile"] = tctx.ProfileID()
	clone.Data["turn_surface"] = strings.TrimSpace(tctx.Turn.TurnSurfaceID)
	clone.Data["workers_in_flight"] = tctx.Turn.WorkersInFlight
	clone.Data["results_pending"] = tctx.Turn.ResultsPending
	clone.Data["direct_work_returns"] = tctx.Turn.DirectWorkReturns
	return &clone
}

func redirectWriteScopeReject(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, path, profileID, tool string, err error) error {
	if err == nil {
		return nil
	}
	var scopeErr *sandbox.ScopeError
	if !errors.As(err, &scopeErr) || scopeErr.Kind != sandbox.ScopeWrite {
		return err
	}
	if path == "" {
		path = scopeErr.Path
	}
	if isOrchestrateCoordinatorTurn(profileID, tctx.Turn.TurnSurfaceID) {
		return orchestrateCommandWriteDenied(tctx.Turn, path, profileID, tool, "redirect")
	}
	var globs []string
	if boundary != nil {
		globs = boundary.WriteGlobsForProfile(ctx, profileID)
	}
	if profileID == "" {
		profileID = toolprofiles.DefaultToolProfileID
	}
	return &toolrejection.ToolReject{
		Code: policycode.WriteScopeDenied,
		Data: map[string]any{
			"path":           path,
			"tool":           tool,
			"profile":        profileID,
			"patterns_list":  formatGlobsMarkdown(globs),
			"patterns_count": len(globs),
			"kind":           "redirect",
		},
	}
}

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
