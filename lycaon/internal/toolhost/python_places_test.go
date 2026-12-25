package toolhost

import (
	"context"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestPythonResponsePlaceCollectors(t *testing.T) {
	const a = "{{paintedwolf-secret:00000000-0000-4000-8000-000000000001}}"
	const b = "{{paintedwolf-secret:00000000-0000-4000-8000-000000000002}}"
	file := pythonruntime.ReferencePlace{Kind: "file", Path: "result.txt", Count: 1}
	resp := &portablepython.ToolResponse{ExecutionID: "e", Stdout: a + a, Stderr: b, UnresolvedPlaces: []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 2}, {Kind: "stderr", Count: 1}, file}}
	for _, tc := range []struct {
		name    string
		collect func(*tools.ToolInvocationOut, *portablepython.ToolResponse)
		places  []pythonruntime.ReferencePlace
		tokens  map[string]struct{}
	}{
		{"direct", recordDirectPythonPlaces, resp.UnresolvedPlaces, nil},
		{"command", recordCommandPythonPlaces, []pythonruntime.ReferencePlace{file}, map[string]struct{}{a: {}, b: {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out tools.ToolInvocationOut
			tc.collect(nil, resp)
			tc.collect(&out, &portablepython.ToolResponse{ExecutionID: "empty"})
			tc.collect(&out, resp)
			tc.collect(&out, &portablepython.ToolResponse{ExecutionID: resp.ExecutionID, UnresolvedPlaces: []pythonruntime.ReferencePlace{{Kind: "stdout", Count: 9}}})
			got := out.Facts.PythonUnresolvedPlaces
			if len(got) != 1 || got[0].ExecutionID != "e" || !reflect.DeepEqual(got[0].Places, tc.places) || !reflect.DeepEqual(got[0].StreamReferences, tc.tokens) {
				t.Fatal("collector lost entry-specific places, stream identities or duplicate-ID semantics")
			}
		})
	}
}

func TestDirectAndManagedPythonOutsidePathsReachInvocationFacts(t *testing.T) {
	imageDir := bundledpython.ImageDir(t)

	ctx := context.Background()
	svc, err := portablepython.NewService(ctx, portablepython.ServiceConfig{
		ImageDir:    imageDir,
		Backend:     pythonruntime.BackendWazeroCompiler,
		ScratchRoot: t.TempDir(),
	})
	testutil.FailErr(t, "new portablepython service", err)
	t.Cleanup(func() { _ = svc.Close(context.Background()) })

	runner := &portablePythonRunner{}
	runner.SetService(svc)

	repoDir := t.TempDir()
	apiDir := t.TempDir()
	scratchDir := t.TempDir()

	baseTC := func(out *tools.ToolInvocationOut) tools.ToolContext {
		return tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess-toolhost-outside", ProjectID: "proj-1", ToolCallID: "call-1"},
			Source: tools.InvocationSource{
				ActiveRootID: "r-api",
				Roots: []projectroot.RootRef{
					{ID: "r-repo", Label: "repo", Variable: "repo", Path: repoDir},
					{ID: "r-api", Label: "api", Variable: "api", Path: apiDir},
				},
			},
			Host:    tools.InvocationHost{SessionScratchDir: scratchDir},
			Effects: tools.InvocationEffects{Out: out},
		}
	}

	t.Run("direct_python_populates_outside_paths_and_active_first_folders", func(t *testing.T) {
		out := &tools.ToolInvocationOut{}
		tc := baseTC(out)
		_, err := runner.Run(ctx, map[string]any{
			"code": "for p in ('/etc/passwd', '/var/log/a.log'):\n    try:\n        open(p)\n    except OSError:\n        pass\n",
		}, tc)
		testutil.FailErr(t, "direct python run", err)
		got := out.Facts.PythonOutsidePaths
		if got.Empty() || got.Summary.Attempts < 2 || len(got.Summary.Samples) != 2 {
			t.Fatalf("direct python outside paths = %+v", got)
		}
		if got.Summary.Samples[0].Path != "/etc/passwd" || got.Summary.Samples[1].Path != "/var/log/a.log" {
			t.Fatalf("direct python sample order = %+v", got.Summary.Samples)
		}
		wantVars := []string{"api", "repo", "scratch"}
		if !reflect.DeepEqual(got.FolderVars, wantVars) {
			t.Fatalf("direct python FolderVars = %v, want %v", got.FolderVars, wantVars)
		}
	})

	t.Run("managed_command_aggregates_multiple_python_runs", func(t *testing.T) {
		programOut := &tools.ToolInvocationOut{}
		for _, code := range []string{
			"try:\n    open('/etc/hosts')\nexcept OSError:\n    pass\n",
			"try:\n    open('/etc/hosts')\nexcept OSError:\n    pass\ntry:\n    open('/opt/extra.txt')\nexcept OSError:\n    pass\n",
		} {
			stageOut := &tools.ToolInvocationOut{}
			_, err := runner.ExecuteCommand(ctx, command.PythonExecutionRequest{
				ToolCtx:  baseTC(stageOut),
				Mode:     pythonruntime.ModeCode,
				Code:     code,
				CWD:      apiDir,
				ReadOnly: true,
			})
			testutil.FailErr(t, "managed python execute", err)
			programOut.MergeChild(ctx, stageOut, tools.MergeStageOK)
		}
		callOut := &tools.ToolInvocationOut{}
		callOut.MergeChild(ctx, programOut, tools.MergeProgram)

		got := callOut.Facts.PythonOutsidePaths
		if got.Empty() || got.Summary.Attempts < 3 || len(got.Summary.Samples) != 2 {
			t.Fatalf("managed command outside paths = %+v", got)
		}
		if got.Summary.Samples[0].Path != "/etc/hosts" || got.Summary.Samples[1].Path != "/opt/extra.txt" {
			t.Fatalf("managed command sample order = %+v", got.Summary.Samples)
		}
		wantVars := []string{"api", "repo", "scratch"}
		if !reflect.DeepEqual(got.FolderVars, wantVars) {
			t.Fatalf("managed command FolderVars = %v, want %v", got.FolderVars, wantVars)
		}
	})
}

func TestBuildPythonLayoutRecordsUnavailableRootsOnError(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()

	// SourceBranch failure on all roots records every root as unavailable rather than silently dropping them.
	tcAllFail := tools.ToolContext{
		Source: tools.InvocationSource{
			SourceWorkspaceKind: "worker", // missing WorkerJobID makes SourceBranch fail
			ActiveRootID:        "r1",
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "r1", Path: dirA},
				{ID: "r2", Label: "r2", Path: dirB},
			},
		},
	}
	layoutAll := projectpaths.BuildPythonLayout(tcAllFail, false)
	if len(layoutAll.Usable) != 0 {
		t.Fatalf("expected 0 usable roots when SourceBranch fails, got %+v", layoutAll.Usable)
	}
	if layoutAll.UnavailableRoots["r1"] == nil || layoutAll.UnavailableRoots["r2"] == nil {
		t.Fatalf("expected both roots recorded in UnavailableRoots, got %+v", layoutAll.UnavailableRoots)
	}

	// Single root failing CallerRootDir (relative path) is recorded as unavailable while healthy root stays usable.
	tcPartial := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "r1",
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "r1", Path: "relative/not-resolvable"},
				{ID: "r2", Label: "r2", Path: dirB},
			},
		},
	}
	layoutPartial := projectpaths.BuildPythonLayout(tcPartial, false)
	if len(layoutPartial.Usable) != 1 || layoutPartial.Usable[0].RootID != "r2" {
		t.Fatalf("expected r2 usable, got %+v", layoutPartial.Usable)
	}
	if layoutPartial.UnavailableRoots["r1"] == nil {
		t.Fatalf("expected r1 recorded in UnavailableRoots, got %+v", layoutPartial.UnavailableRoots)
	}
}
