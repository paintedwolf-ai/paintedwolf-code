package native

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

// assertProfileWriteScope applies profile restrictions to content writes, including redirects.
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
	projectDir, scopeRel := workerWriteScopeDir(tctx, resolved)
	return AssertToolWriteScope(ctx, boundary, tctx, projectDir, scopeRel, path, tool)
}

func assertResolvedProfileWriteGlobs(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, resolved projectpaths.Resolved, path, tool string) error {
	if boundary == nil {
		return nil
	}
	projectDir, scopeRel := workerWriteScopeDir(tctx, resolved)
	profile := tctx.ProfileID()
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
		return boundary.AssertNamedWriteGlobs(ctx, scopeRel, toolcontract.CoordinatorProductWriteScope)
	}
	return boundary.AssertWriteGlobs(ctx, projectDir, scopeRel, profile)
}

// AssertToolWriteScope checks an already resolved path against the active
// profile and surface, including the coordinator's protected progress paths.
func AssertToolWriteScope(ctx context.Context, boundary *sandbox.Boundary, tctx tools.ToolContext, projectDir, scopeRel, path, tool string) error {
	profile := tctx.ProfileID()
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

// Worker write scopes are relative to the isolated branch root.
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
