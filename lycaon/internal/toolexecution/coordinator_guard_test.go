package toolexecution_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

func coordinatorGuardBoundary(t *testing.T) *sandbox.Boundary {
	t.Helper()
	b := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	scopes, err := sandbox.LoadPathScopes()
	testutil.FailErr(t, "LoadPathScopes", err)
	b.SetPathScopes(scopes)
	return b
}

func coordinatorGuardToolContext(dir string) tools.ToolContext {
	roots := []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}
	return tools.ToolContext{
		Source: tools.InvocationSource{Roots: roots, ActiveRootID: "r1"},
	}
}

func TestCoordinatorGuardStructuredReject(t *testing.T) {
	boundary := coordinatorGuardBoundary(t)
	profilePolicy := toolprofiles.NewProfilePolicyEngine(boundary)
	guard := profilePolicy
	reg := tools.NewDefaultRegistry()
	_ = reg.Register("write", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		path, _ := args["path"].(string)
		if path == "" {
			return "", fmt.Errorf("missing path")
		}
		if err := native.AssertToolWriteScope(ctx, boundary, tctx, tctx.ActiveRootPath(), path, path, "write"); err != nil {
			return "", err
		}
		return "ok", nil
	})
	exec := toolexecution.NewExecutor(guard, reg, "implement")

	root := t.TempDir()
	tctx := coordinatorGuardToolContext(root)
	tctx.Identity.Agent = "coordinator"
	tctx.Turn.TurnSurfaceID = toolcontract.SurfaceImplementDispatch
	// The write scope blocks off-investigate product writes; orchestrate-write
	// guidance comes from the promptloop surface check.
	_, err := exec.Invoke(context.Background(), "write", map[string]any{"path": "main.go", "content": "x"}, tctx)
	if err == nil {
		t.Fatal("expected coordinator write to be blocked")
	}
}

func TestCoordinatorInvestigateProductWriteAllowed(t *testing.T) {
	boundary := coordinatorGuardBoundary(t)
	profilePolicy := toolprofiles.NewProfilePolicyEngine(boundary)
	reg := tools.NewDefaultRegistry()
	_ = reg.Register("write", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		path, _ := args["path"].(string)
		if err := native.AssertToolWriteScope(ctx, boundary, tctx, tctx.ActiveRootPath(), path, path, "write"); err != nil {
			return "", err
		}
		return "ok", nil
	})
	exec := toolexecution.NewExecutor(profilePolicy, reg, "implement")

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	tctx := coordinatorGuardToolContext(root)
	tctx.Identity.Agent = "coordinator"
	tctx.Turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate
	out, err := exec.Invoke(context.Background(), "write", map[string]any{
		"path":    "src/foo.go",
		"content": "package foo",
	}, tctx)
	if err != nil {
		t.Fatalf("investigate product write: %v", err)
	}
	if out != "ok" {
		t.Fatalf("out = %q", out)
	}
}

// Investigate write scope allows product paths, including dependency trees, and
// project overlay paths; overlay writes reach agent-policy approval.
func TestCoordinatorInvestigateAllowsProductAndOverlayWrites(t *testing.T) {
	boundary := coordinatorGuardBoundary(t)
	profilePolicy := toolprofiles.NewProfilePolicyEngine(boundary)
	reg := tools.NewDefaultRegistry()
	_ = reg.Register("write", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		path, _ := args["path"].(string)
		return "", boundary.AssertNamedWriteScope(ctx, tctx.ActiveRootPath(), path, toolcontract.CoordinatorProductWriteScope)
	})
	exec := toolexecution.NewExecutor(profilePolicy, reg, "implement")

	tctx := coordinatorGuardToolContext(t.TempDir())
	tctx.Identity.Agent = "coordinator"
	tctx.Turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate
	for _, p := range []string{
		"node_modules/pkg/index.js",
		"vendor/pkg/foo.go",
		"src/app.go",
		settingsoverlay.Rel("rules/build.yaml"),
		settingsoverlay.Rel("ignores.yaml"),
	} {
		if _, err := exec.Invoke(context.Background(), "write", map[string]any{
			"path":    p,
			"content": "x",
		}, tctx); err != nil {
			t.Fatalf("path %q must not be denied by investigate write scope: %v", p, err)
		}
	}
}

func TestCoordinatorInvestigateAllowsPlanNotes(t *testing.T) {
	boundary := coordinatorGuardBoundary(t)
	profilePolicy := toolprofiles.NewProfilePolicyEngine(boundary)
	reg := tools.NewDefaultRegistry()
	_ = reg.Register("write", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		path, _ := args["path"].(string)
		if err := native.AssertToolWriteScope(ctx, boundary, tctx, tctx.ActiveRootPath(), path, path, "write"); err != nil {
			return "", err
		}
		return "ok", nil
	})
	exec := toolexecution.NewExecutor(profilePolicy, reg, "implement")

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, settingsoverlay.DirName(), "blueprints"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	tctx := coordinatorGuardToolContext(root)
	tctx.Identity.Agent = "coordinator"
	tctx.Turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate
	out, err := exec.Invoke(context.Background(), "write", map[string]any{
		"path":    settingsoverlay.Rel("blueprints/foo.md"),
		"content": "# notes",
	}, tctx)
	if err != nil {
		t.Fatalf("plan note write: %v", err)
	}
	if out != "ok" {
		t.Fatalf("out = %q", out)
	}
}

func TestCoordinatorInvestigateRejectsShadowBoardPath(t *testing.T) {
	boundary := coordinatorGuardBoundary(t)
	profilePolicy := toolprofiles.NewProfilePolicyEngine(boundary)
	reg := tools.NewDefaultRegistry()
	_ = reg.Register("write", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		path, _ := args["path"].(string)
		if err := native.AssertToolWriteScope(ctx, boundary, tctx, tctx.ActiveRootPath(), path, path, "write"); err != nil {
			return "", err
		}
		return "ok", nil
	})
	exec := toolexecution.NewExecutor(profilePolicy, reg, "implement")

	for _, path := range []string{settingsoverlay.Rel("plans/board.md"), settingsoverlay.Rel("plans/board.plan.md")} {
		tctx := coordinatorGuardToolContext(t.TempDir())
		tctx.Identity.Agent = "coordinator"
		tctx.Turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate
		_, err := exec.Invoke(context.Background(), "write", map[string]any{
			"path":    path,
			"content": "# shadow board",
		}, tctx)
		if err == nil {
			t.Fatalf("expected shadow board reject for %q", path)
		}
		if !strings.Contains(err.Error(), "COORDINATOR_PROGRESS_SHADOW_BOARD") {
			t.Fatalf("path %q: expected shadow board code, got: %v", path, err)
		}
	}
}
