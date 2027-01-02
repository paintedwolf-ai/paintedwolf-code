package toolhost

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestPythonApprovalBindingRevalidationAndWorktreeSwitch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := t.TempDir()
	wt1 := filepath.Join(base, "wt1")
	wt2 := filepath.Join(base, "wt2")
	for _, d := range []string{wt1, wt2} {
		testutil.FailErr(t, "mkdir tools", os.MkdirAll(filepath.Join(d, "tools"), 0o755))
		testutil.FailErr(t, "write run.py", os.WriteFile(filepath.Join(d, "tools", "run.py"), []byte("print('v1')\n"), 0o644))
	}

	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "r-app",
			Roots: []projectroot.RootRef{{
				ID:        "r-app",
				Label:     "app",
				Variable:  "app",
				Path:      wt1,
				IsPrimary: true,
			}},
		},
	}

	layout1 := projectpaths.BuildPythonLayout(tc, false)
	boundCWD, err := projectpaths.BindPythonCWD(ctx, tc, layout1, "")
	testutil.FailErr(t, "bind cwd", err)

	// 1. Missing script fails before approval.
	if _, err := projectpaths.BindPythonScript(ctx, tc, layout1, boundCWD, "tools/missing.py"); err == nil {
		t.Fatal("expected missing script to fail before approval")
	}

	// 2. Bind existing script before approval.
	boundScript, err := projectpaths.BindPythonScript(ctx, tc, layout1, boundCWD, "tools/run.py")
	testutil.FailErr(t, "bind script", err)
	testutil.FailErr(t, "revalidate unchanged script", projectpaths.RevalidatePythonBoundTarget(ctx, tc, layout1, boundScript))

	// 3. Replace script file during approval pause (new inode) -> revalidation rejects!
	tmpScript := filepath.Join(wt1, "tools", "run.py.new")
	testutil.FailErr(t, "write replaced script", os.WriteFile(tmpScript, []byte("print('replaced')\n"), 0o644))
	testutil.FailErr(t, "swap script", os.Rename(tmpScript, filepath.Join(wt1, "tools", "run.py")))
	if err := projectpaths.RevalidatePythonBoundTarget(ctx, tc, layout1, boundScript); err == nil {
		t.Fatal("expected replaced script to fail revalidation after approval pause")
	}

	// 4. Worktree switch during approval pause -> revalidation rejects old bound target,
	//    while new layout produces matching host path, folder variable, and bound script path.
	tcSwitched := tc
	tcSwitched.Source.Roots = []projectroot.RootRef{{
		ID:        "r-app",
		Label:     "app",
		Variable:  "app",
		Path:      wt2,
		IsPrimary: true,
	}}
	layout2 := projectpaths.BuildPythonLayout(tcSwitched, false)
	if err := projectpaths.RevalidatePythonBoundTarget(ctx, tcSwitched, layout2, boundCWD); err == nil {
		t.Fatal("expected switched worktree to fail revalidation of prior bound cwd")
	}

	// Compare host path, folder variable, and returned bound path after worktree switch.
	env2 := layout2.FolderEnv()
	wantWT2 := filepath.ToSlash(wt2)
	if env2["app"] != wantWT2 {
		t.Fatalf("switched folder variable app = %q, want %q", env2["app"], wantWT2)
	}
	boundCWD2, err := projectpaths.BindPythonCWD(ctx, tcSwitched, layout2, "$app")
	testutil.FailErr(t, "bind switched cwd", err)
	if boundCWD2.GuestPath != wantWT2 {
		t.Fatalf("switched bound cwd = %q, want %q", boundCWD2.GuestPath, wantWT2)
	}
	boundScript2, err := projectpaths.BindPythonScript(ctx, tcSwitched, layout2, boundCWD2, "$app/tools/run.py")
	testutil.FailErr(t, "bind switched script", err)
	wantScript2 := filepath.ToSlash(filepath.Join(wt2, "tools", "run.py"))
	if boundScript2.GuestPath != wantScript2 {
		t.Fatalf("switched bound script = %q, want %q", boundScript2.GuestPath, wantScript2)
	}
}

func TestPythonCommandHelpUsesInvocationAuthority(t *testing.T) {
	svc := bundledPythonService(t)
	ctx := toolexecution.WithSecretBindings(t.Context(), map[string]string{})
	for _, missing := range []string{"none", "offer", "resolver", "project", "ask", "mutation", "network", "invocation-read-only", "source-read-only", "read-scope-with-branch", "worker-without-branch", "write-worker"} {
		t.Run(missing, func(t *testing.T) {
			classes := []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly}
			if missing != "mutation" {
				classes = append(classes, toolcontract.CommandMutation)
			}
			if missing != "network" {
				classes = append(classes, toolcontract.CommandNetworkEgress)
			}
			effects, err := toolcontract.NewCommandEffects(classes...)
			testutil.FailErr(t, "build command profile", err)
			profile := sandbox.ToolProfile{ID: "implement", Tools: map[string]bool{"command": missing != "offer"}, CommandEffects: effects}
			boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{profile})
			if err := boundary.AssertToolAllowed(ctx, profile.ID, "command", sandbox.ToolAccessProfile); err != nil {
				if missing != "offer" {
					t.Fatalf("command help unavailable: %v", err)
				}
				return
			}
			if missing == "offer" {
				t.Fatal("unoffered command admitted to help")
			}
			secrets := new(toolexecution.Secrets)
			if missing != "resolver" {
				secrets.SetSecretResolver(new(secretcap.Service))
			}
			runner := portablePythonRunner{service: svc, boundary: boundary, secrets: secrets}
			var tc tools.ToolContext
			tc.Identity.Agent = profile.ID
			if missing != "project" {
				tc.Identity.ProjectID = "project"
			}
			tc.Source.AskMode = missing == "ask"
			tc.Source.ReadOnly = missing == "source-read-only" || missing == "read-scope-with-branch"
			if missing == "read-scope-with-branch" || missing == "worker-without-branch" || missing == "write-worker" {
				tc.Identity.WorkerJobID = "job"
				if missing != "worker-without-branch" {
					tc.Source.WorkerBranchRoot = t.TempDir()
				}
			}
			response, err := runner.ExecuteCommand(ctx, command.PythonExecutionRequest{
				Mode: pythonruntime.ModeModule, Module: "portablepython.help", Args: []string{"requests"},
				ToolCtx: tc, ReadOnly: missing == "invocation-read-only",
			})
			testutil.FailErr(t, "execute command help", err)
			want := missing == "none" || missing == "write-worker"
			if response.ExitCode != 0 || strings.Contains(response.Stdout, `os.environ["NAME"]`) != want {
				t.Fatalf("managed request help differs from expected authority, exit=%d", response.ExitCode)
			}
		})
	}
}
