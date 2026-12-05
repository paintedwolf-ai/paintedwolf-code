package toolhost

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestPythonCommandHelpUsesInvocationAuthority(t *testing.T) {
	if os.Getenv(portablepython.EnvImageDir) == "" && os.Getenv(pythonruntime.EnvEngineDir) == "" && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" {
		t.Skip("native Python qualification requires the staged image and engine")
	}
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "stage portable Python", err)
	t.Cleanup(func() { testutil.FailErr(t, "close portable Python", svc.Close(context.Background())) })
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
