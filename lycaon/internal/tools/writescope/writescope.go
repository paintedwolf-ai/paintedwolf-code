// Package writescope decides whether a call may write a path under its profile
// and surface, and states the refusal. File tools, redirects, commands and
// Python writes share it.
package writescope

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// CoordinatorProfile is the tool profile of a chat's lead.
const CoordinatorProfile = "coordinator"

// Assert resolves the path a call names and checks it.
func Assert(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, path, tool string) error {
	if boundary == nil {
		return nil
	}
	resolved, err := projectpaths.ResolveWrite(ctx, nil, tctx, path)
	if err != nil {
		return err
	}
	return AssertResolved(ctx, boundary, tctx, resolved, path, tool)
}

// AssertResolved checks a path that is already resolved.
func AssertResolved(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, resolved projectpaths.Resolved, path, tool string) error {
	if boundary == nil {
		return nil
	}
	projectDir, scopeRel := branchScope(tctx, resolved)
	return AssertAt(ctx, boundary, tctx, projectDir, scopeRel, path, tool)
}

// Check returns the check that every prepared change of a call crosses.
func Check(boundary *sandbox.Boundary, tool string) tools.WriteScopeCheck {
	return func(ctx context.Context, tc tools.ToolContext, path string) error {
		resolved, err := projectpaths.ResolveWrite(ctx, nil, tc, path)
		if err == nil {
			err = AssertResolved(ctx, boundary, tc, resolved, resolved.DisplayPath, tool)
		}
		return RejectInProgram(ctx, boundary, tc, "", tc.ProfileID(), tool, "", err)
	}
}

// AssertAt checks a place below projectDir. A surface on which the lead writes
// product files uses their scope and refuses copies of the progress board.
func AssertAt(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, projectDir, scopeRel, path, tool string) error {
	profile := tctx.ProfileID()
	if profile != CoordinatorProfile || !surface.SurfaceAdmitsProductWrites(tctx.Turn.TurnSurfaceID) {
		return boundary.AssertWriteScope(ctx, projectDir, scopeRel, profile)
	}
	if progress.IsShadowBoardPath(path) {
		return &toolrejection.ToolReject{
			Code: policycode.CoordinatorProgressShadowBoard,
			Data: map[string]any{"path": path, "tool": tool},
		}
	}
	return boundary.AssertNamedWriteScope(ctx, projectDir, scopeRel, toolcontract.CoordinatorProductWriteScope)
}

// branchScope places a worker's file relative to its own branch root.
func branchScope(tctx tools.ToolContext, resolved projectpaths.Resolved) (projectDir, scopeRel string) {
	branch := strings.TrimSpace(tctx.Source.WorkerBranchRoot)
	if branch == "" {
		return resolved.Root.Path, resolved.ScopeRel
	}
	if canon, err := filepath.EvalSymlinks(branch); err == nil {
		branch = canon
	}
	return branch, resolved.ScopeRel
}
