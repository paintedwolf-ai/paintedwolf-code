package command

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func testToolContext(root string) tools.ToolContext {
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "implement"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "primary", Path: root, IsPrimary: true}}},
	}
}

func TestCommandIORedirectWriteScope(t *testing.T) {
	root := t.TempDir()
	b := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{
		{ID: "implement", Tools: map[string]bool{"write": true, "command": true}},
	})
	io, err := commandIOFor(context.Background(), b, testToolContext(root), map[string]any{
		"command": "true >> out.log",
	}, "command")
	testutil.FailErr(t, "CommandIO redirect", err)
	if io.Redirect == nil || filepath.ToSlash(io.Redirect.Files["out.log"].Rel) != "out.log" {
		t.Fatalf("io = %#v", io)
	}
}

func TestCommandIORedirectRejectsOutOfScope(t *testing.T) {
	root := t.TempDir()
	b := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{
		{ID: "plan_writer", Tools: map[string]bool{"write": true, "command": true}, WriteGlobs: []string{settingsoverlay.Rel("blueprints/**")}},
	})
	tctx := testToolContext(root)
	tctx.Identity.Agent = "plan_writer"
	_, err := commandIOFor(context.Background(), b, tctx, map[string]any{
		"command": "true > src/out.log",
	}, "command")
	if err == nil {
		t.Fatal("expected write-scope rejection")
	}
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.WriteScopeDenied {
		t.Fatalf("err = %v want WRITE_SCOPE_DENIED ToolReject", err)
	}
	if reject.Data["kind"] != "redirect" {
		t.Fatalf("kind = %v want redirect", reject.Data["kind"])
	}
	if reject.Data["tool"] != "command" {
		t.Fatalf("tool = %v want command", reject.Data["tool"])
	}
}

func TestCommandIORedirectRejectsCoordinator(t *testing.T) {
	root := t.TempDir()
	b := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{
		{ID: "coordinator", Tools: map[string]bool{"command": true}, WriteGlobs: []string{settingsoverlay.Rel("blueprints/**")}},
	})
	tctx := testToolContext(root)
	tctx.Identity.Agent = "coordinator"
	_, err := commandIOFor(context.Background(), b, tctx, map[string]any{
		"command": "true > src/out.log",
	}, "command")
	if err == nil {
		t.Fatal("expected write-scope rejection")
	}
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.WriteScopeDenied {
		t.Fatalf("err = %v want WRITE_SCOPE_DENIED ToolReject (coordinator redirect)", err)
	}
	if reject.Data["kind"] != "redirect" {
		t.Fatalf("kind = %v want redirect", reject.Data["kind"])
	}
}

// On the investigate surface a redirect crosses the same write scope as write
// and edit: ordinary project and overlay files can receive output.
func TestCommandIORedirectSharesInvestigateWriteScope(t *testing.T) {
	root := t.TempDir()
	b := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{
		{ID: "coordinator", Tools: map[string]bool{"command": true}, WriteGlobs: []string{settingsoverlay.Rel("blueprints/**")}},
	})
	scopes, err := sandbox.LoadPathScopes()
	if err != nil {
		t.Fatalf("LoadPathScopes: %v", err)
	}
	b.SetPathScopes(scopes)
	tctx := testToolContext(root)
	tctx.Identity.Agent = "coordinator"
	tctx.Turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate

	io, err := commandIOFor(context.Background(), b, tctx, map[string]any{
		"command": "true > scratch/git-status.txt",
	}, "command")
	if err != nil {
		t.Fatalf("product-tree redirect on investigate: %v", err)
	}
	if io.Redirect == nil || len(io.Redirect.Files) != 1 {
		t.Fatalf("redirect not wired: %+v", io)
	}

	_, err = commandIOFor(context.Background(), b, tctx, map[string]any{
		"command": "true > " + settingsoverlay.Rel("notes.txt"),
	}, "command")
	testutil.FailErr(t, "resolve ordinary overlay output", err)
}

func TestCommandIOBindsInlineRedirectionPerStage(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(root, "sub"), 0o755))
	testutil.FailErr(t, "write input", os.WriteFile(filepath.Join(root, "sub", "in.txt"), []byte("x"), 0o644))
	b := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{
		{ID: "implement", Tools: map[string]bool{"read": true, "write": true, "command": true}},
	})
	args := map[string]any{"command": "sort < in.txt > out.log 2>> err.log", "cwd": "sub"}
	io, err := commandIOFor(context.Background(), b, testToolContext(root), args, "command")
	testutil.FailErr(t, "CommandIO inline redirections", err)
	if io.Redirect == nil {
		t.Fatalf("redirections are not bound: %#v", io)
	}
	for _, written := range []string{"in.txt", "out.log", "err.log"} {
		loc, ok := io.Redirect.Files[written]
		if !ok || filepath.ToSlash(loc.Rel) != "sub/"+written {
			t.Fatalf("%s bound to %+v (ok=%v), want sub/%s under the cwd", written, loc, ok, written)
		}
	}
}

// commandIOFor resolves a call's stream files.
func commandIOFor(ctx context.Context, b *sandbox.Boundary, tctx tools.ToolContext, args map[string]any, tool string) (hostcmd.IOParams, error) {
	plan, err := commandsurface.ParsePlan(args)
	if err != nil {
		return hostcmd.IOParams{}, err
	}
	return CommandIO(ctx, b, tctx, plan, tool)
}

func TestCommandIOInlineReadResolveFailure(t *testing.T) {
	root := t.TempDir()
	b := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{
		{ID: "implement", Tools: map[string]bool{"read": true, "write": true, "command": true}},
	})
	args := map[string]any{"command": "sort < /outside/missing.txt"}
	_, err := commandIOFor(t.Context(), b, testToolContext(root), args, "command")
	if err == nil {
		t.Fatal("expected error resolving outside inline read")
	}
}

func TestCommitCommandOutputWithoutCommitter(t *testing.T) {
	// Registering the native tools in this binary installs the committer.
	previous := defaultOutputCommitter
	SetOutputCommitter(nil)
	t.Cleanup(func() { SetOutputCommitter(previous) })
	err := commitCommandOutput(t.Context(), tools.ToolContext{}, fseffect.Location{}, strings.NewReader("out"), false)
	if err == nil || !strings.Contains(err.Error(), "output committer not configured") {
		t.Fatalf("err = %v, want output committer not configured", err)
	}
}

func TestBR09CommandRedirectAndEffectMapping(t *testing.T) {
	orchestrateSurfaces := []string{
		"implement_routing",
		surface.SurfaceImplementDispatch,
		surface.SurfaceImplementPark,
		surface.SurfaceImplementOverlayReview,
		surface.SurfaceImplementOverlayPromote,
	}
	scopeErr := &sandbox.ScopeError{
		Kind:    sandbox.ScopeWrite,
		Profile: coordinatorProfileID,
		Path:    "out.txt",
	}

	for _, surf := range orchestrateSurfaces {
		for _, dwr := range []bool{false, true} {
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{Agent: coordinatorProfileID},
				Turn: tools.InvocationTurn{
					TurnSurfaceID:     surf,
					WorkersInFlight:   1,
					ResultsPending:    1,
					DirectWorkReturns: dwr,
				},
			}

			err := redirectWriteScopeReject(t.Context(), nil, tctx, "out.txt", coordinatorProfileID, "command", scopeErr)
			var tr *toolrejection.ToolReject
			if !errors.As(err, &tr) || tr.Code != policycode.CoordinatorOrchestrateWriteDenied {
				t.Fatalf("redirectWriteScopeReject(%s) = %v, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", surf, err)
			}
			if tr.Data["workers_in_flight"] != 1 || tr.Data["results_pending"] != 1 || tr.Data["direct_work_returns"] != dwr {
				t.Fatalf("redirectWriteScopeReject(%s) data = %+v", surf, tr.Data)
			}

			effRej := &toolrejection.ToolReject{
				Code: policycode.CommandEffectNotAllowed,
				Data: map[string]any{"command": "mkdir", "class": "mutation"},
			}
			mapped := mapOrchestrateCommandEffectReject(tctx, effRej)
			if mapped == nil || mapped.Code != policycode.CoordinatorOrchestrateWriteDenied {
				t.Fatalf("mapOrchestrateCommandEffectReject(%s) = %+v, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", surf, mapped)
			}
			if mapped.Data["workers_in_flight"] != 1 || mapped.Data["results_pending"] != 1 || mapped.Data["direct_work_returns"] != dwr || mapped.Data["turn_surface"] != surf {
				t.Fatalf("mapOrchestrateCommandEffectReject(%s) data = %+v", surf, mapped.Data)
			}
		}
	}

	obsCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: coordinatorProfileID},
		Turn:     tools.InvocationTurn{TurnSurfaceID: "observe_investigate"},
	}
	if mapped := mapOrchestrateCommandEffectReject(obsCtx, &toolrejection.ToolReject{Code: policycode.CommandEffectNotAllowed}); mapped != nil {
		t.Fatalf("observe_investigate should not map to COORDINATOR_ORCHESTRATE_WRITE_DENIED, got %+v", mapped)
	}
}

func TestRedirectReportsOnlyUsableScopePatterns(t *testing.T) {
	root := t.TempDir()
	profile := sandbox.ToolProfile{ID: "implement", Tools: map[string]bool{"write": true, "command": true}, WriteGlobs: []string{"work/{self}/**", "work/{job}/**"}}
	b := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{profile})
	for _, tokens := range []sandbox.ScopeTokens{{}, {Self: "alice", Job: "*"}, {Self: "..", Job: "alice"}} {
		ctx := sandbox.WithScopeTokens(t.Context(), tokens)
		_, err := commandIOFor(ctx, b, testToolContext(root), map[string]any{"command": "true > src/out.log"}, "command")
		var rejection *toolrejection.ToolReject
		if !errors.As(err, &rejection) || rejection.Code != policycode.WriteScopeDenied {
			t.Fatalf("tokens %+v: want scope denial, got %v", tokens, err)
		}
		var want []string
		if tokens.Self == "alice" || tokens.Job == "alice" {
			want = []string{"work/alice/**"}
		}
		if rejection.Data["patterns_count"] != len(want) || rejection.Data["patterns_list"] != toolrejection.PatternsList(want) {
			t.Errorf("tokens %+v, report %v", tokens, rejection.Data)
		}
	}
}
