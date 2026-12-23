package contract

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/capability"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolscope"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// No-folder prompts name only available tools.

func TestNoFolderCoordinatorToolsSubsetOfAllowlist(t *testing.T) {
	t.Parallel()
	allow, err := toolscope.NoFolderAllowlist()
	contractcheck.FailErr(t, "NoFolderAllowlist", err)
	allowed := make(map[string]struct{}, len(allow))
	for _, name := range allow {
		allowed[name] = struct{}{}
	}
	surfaces := loadImplementSurfaces(t)
	for surfaceID, surfaceTools := range surfaces {
		filtered, err := surface.FilterSurfaceToolsForRootCount(surfaceTools, 0)
		contractcheck.FailErr(t, "FilterSurfaceToolsForRootCount", err)
		for _, name := range filtered {
			if _, ok := allowed[name]; !ok {
				t.Fatalf("%s at 0 roots exposes %q outside no_folder_allowlist", surfaceID, name)
			}
		}
	}
	// Off-list surface tools must require project roots.
	for surfaceID, surfaceTools := range surfaces {
		for _, name := range surfaceTools {
			if _, ok := allowed[name]; ok {
				continue
			}
			if !toolscope.RequiresProjectRoots(name) {
				t.Fatalf("%s carries %q, which is off the allowlist yet not root-requiring", surfaceID, name)
			}
		}
	}
}

// Visibility and denial share the no-folder catalog.
func TestNoFolderDenyGateAndSurfaceAgree(t *testing.T) {
	t.Parallel()
	allow, err := toolscope.NoFolderAllowlist()
	contractcheck.FailErr(t, "NoFolderAllowlist", err)

	reg := conditions.NewRegistry()
	contractcheck.FailErr(t, "RegisterProjectToolConditions", conditions.RegisterProjectToolConditions(reg))
	requiresRoots := func(tool string, args map[string]any) bool {
		got, evalErr := reg.Evaluate("tool_requires_project_roots",
			conditions.EvalContext{ToolName: tool, ToolArgs: args, ProjectRootCount: 0})
		contractcheck.FailErr(t, "evaluate tool_requires_project_roots", evalErr)
		return got
	}

	for _, name := range allow {
		for _, args := range []map[string]any{nil, {"query": "value"}, {"path": "file.go"}} {
			if requiresRoots(name, args) {
				t.Errorf("%q with args=%v is on no_folder_allowlist but the deny rule refuses it at 0 roots", name, args)
			}
		}
	}
	// Host-effect and retired tools require a project root regardless of arguments.
	for _, name := range []string{"command", "verify", "terminal_open", "read", "write", "grep", "git_status", "summarize"} {
		for _, args := range []map[string]any{nil, {"content": "inline", "task": "summarize"}} {
			if !requiresRoots(name, args) {
				t.Errorf("%q with args=%v reaches a project or is retired at 0 roots — the deny rule must refuse it", name, args)
			}
		}
	}
	// Unknown tools require a project root.
	if !requiresRoots("tool_that_does_not_exist_yet", nil) {
		t.Error("an unlisted tool must require a folder")
	}
}

func TestNoFolderSpawnRosterWebResearcherOnly(t *testing.T) {
	t.Parallel()
	roster := inject.ResolveAgentRoster(surfaceImplementRouting, spawn.AmbientAllowedAgents(), 0, false, true).Effective
	if !slices.Equal(roster, []string{"web-researcher"}) {
		t.Fatalf("0-root roster = %v, want only web-researcher", roster)
	}
}

func renderCoordinatorTripartiteAtRootCount(t *testing.T, rootCount int, forcedSurfaceID string) string {
	t.Helper()
	sess := &api.Session{Posture: api.SessionPostureBuild, WorkspacePath: ""}
	if rootCount > 0 {
		sess.WorkspacePath = "/tmp/fixture-project"
	}
	var roots []projectroot.RootRef
	if rootCount >= 1 {
		roots = []projectroot.RootRef{{ID: "r1", Label: "main", Path: sess.WorkspacePath, IsPrimary: true}}
	}
	if rootCount >= 2 {
		roots = append(roots, projectroot.RootRef{ID: "r2", Label: "den", Path: "/tmp/fixture-den", IsPrimary: false})
	}
	runCtx := api.CoordinatorRunContext{AllowedAgents: spawn.AmbientAllowedAgents()}
	return renderCoordinatorTripartiteForRunContextWithRoots(t, runCtx, sess, "Hi", nil, forcedSurfaceID, roots)
}

func renderCoordinatorTripartiteForRunContextWithRoots(
	t *testing.T,

	runCtx api.CoordinatorRunContext,
	sess *api.Session,
	userPrompt string,
	history []api.Message,
	forcedSurfaceID string,
	roots []projectroot.RootRef,
) string {
	t.Helper()
	engine := contractcheck.BundledPromptEngineForRoot(t)
	var profile surface.TurnProfile
	runCtx = bindFixturePhase(t, runCtx)
	if strings.TrimSpace(forcedSurfaceID) != "" {
		profile = surface.ResolveTurnProfileForSurface(forcedSurfaceID, runCtx, sess)
	} else {
		history = coordinatorTurnHistory(history, userPrompt)
		profile = surface.ResolveTurnProfile(runCtx, sess, history)
	}
	transition := surface.ComputeModeTransition("", surfacecatalog.ExecutionMode(profile.SurfaceID), nil)
	vars := mergeCoordinatorSurfaceVars(t, profile.SurfaceID)
	prompts.MergeWorkspaceRootsVars(vars, roots, "")
	err := prompts.MergeCoordinatorPromptVars(profile.SurfaceID, prompts.ExecutionModePromptTransition{ExecutionModePrevious: transition.ExecutionModePrevious,
		ExecutionModeEntered: transition.ExecutionModeEntered, ExecutionModeLeft: transition.ExecutionModeLeft,
	}, "", vars)
	contractcheck.FailErr(t, "merge coordinator prompt vars", err)
	reader := coordinatorTestReader(t, profile.SurfaceID, len(roots))
	mergeReachableSkillRoster(t, vars, reader)
	if err := capability.MergeForTurn(vars, reader, runCtx.AllowedAgents); err != nil {
		t.Fatalf("MergeForTurn: %v", err)
	}
	vars, err = prompts.Vars(reader, vars)
	contractcheck.FailErr(t, "prompts.Vars", err)
	mergeWidestUnitBlocks(t, engine, profile.SurfaceID, vars)
	var parts []string
	for _, ref := range append([]string{"agents/coordinator-core.md"}, modeTemplateRefs(profile)...) {
		chunk, err := engine.Render(context.Background(), ref, vars)
		if err != nil {
			t.Fatalf("render %q: %v", ref, err)
		}
		if trimmed := strings.TrimSpace(chunk); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	if profile.SurfaceTemplate != "" {
		chunk, err := engine.Render(context.Background(), profile.SurfaceTemplate, vars)
		if err != nil {
			t.Fatalf("render surface %q: %v", profile.SurfaceTemplate, err)
		}
		if trimmed := strings.TrimSpace(chunk); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, "\n\n")
}
