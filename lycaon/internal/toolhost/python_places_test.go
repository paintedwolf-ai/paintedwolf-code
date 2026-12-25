package toolhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/portablepython/settlementtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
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

	// Single root failing CallerRootDir (whitespace path) is recorded as unavailable while healthy root stays usable.
	tcPartial := tools.ToolContext{
		Source: tools.InvocationSource{
			ActiveRootID: "r1",
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "r1", Path: "   "},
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

type failOnceProjects struct {
	failOnce bool
	proj     *project.Project
}

func (f *failOnceProjects) Get(context.Context, string) (*project.Project, error) {
	if f.failOnce {
		f.failOnce = false
		return nil, errors.New("temporary project store read failure")
	}
	return f.proj, nil
}

func TestFinishPythonChangesWaitsWhenProjectCannotBeReadOnce(t *testing.T) {
	ctx := t.Context()
	svc := bundledPythonService(t)
	sqlDB := settlementtest.Database(t, filepath.Join(t.TempDir(), "sessions.db"))
	store := portablepython.NewSettlementStore(sqlDB)
	svc.SetSettlementStore(store)

	repoDir := t.TempDir()
	projStore := &failOnceProjects{
		failOnce: true,
		proj: &project.Project{
			ID:    "proj-1",
			Roots: []project.Root{{ID: "r1", ProjectID: "proj-1", Path: repoDir, IsPrimary: true}},
		},
	}
	scopeSvc := scope.New(nil)
	scopeSvc.SetProjects(projStore)

	sess := &api.Session{ID: "sess-1", ProjectID: "proj-1", WorkspaceRootID: "r1"}
	services := CommandServices{pythonRunner: &portablePythonRunner{}}
	services.SetPortablePython(svc)
	services.BindPythonChanges(PythonChangePlaces{
		ToolContext: func(ctx context.Context, sessionID, _ string) (tools.ToolContext, error) {
			roots, err := scopeSvc.Roots(ctx, sess)
			if err != nil {
				return tools.ToolContext{}, err
			}
			return tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: sess.ProjectID},
				Source:   tools.InvocationSource{ActiveRootID: "r1", Roots: roots},
			}, nil
		},
	})

	record := portablepython.SettlementRecord{
		ExecutionID: "exec-project-read-once",
		Outcome:     portablepython.DatabaseDecided,
		Scope:       portablepython.SettlementScope{SessionID: sess.ID, ProjectID: sess.ProjectID},
		Call:        portablepython.SettlementCall{ToolCallID: "call-1"},
	}
	step := pythondocuments.StagedFileMutation{
		Operation:        "create",
		Target:           pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "resumed.txt"},
		Data:             []byte("saved-after-retry"),
		HasModifiedBytes: true,
		Mode:             0o600,
		BaseRevision:     pythondocuments.DocumentRevision{RootID: "r1", Absent: true},
	}
	testutil.FailErr(t, "decide step", store.Decide(ctx, record, []pythondocuments.StagedFileMutation{step}))

	// First attempt: project cannot be read once -> step stays open with its content.
	testutil.FailErr(t, "first resume", services.FinishPythonChanges(ctx))
	if _, err := os.Stat(filepath.Join(repoDir, "resumed.txt")); !os.IsNotExist(err) {
		t.Fatalf("resumed.txt should not exist after failed project read, stat err=%v", err)
	}
	var openCount int
	testutil.FailErr(t, "count open steps", sqlDB.QueryRowContext(ctx, "SELECT count(content) FROM python_settlement_steps WHERE finished = 0").Scan(&openCount))
	if openCount != 1 {
		t.Fatalf("expected 1 open step with content after failed project read, got %d", openCount)
	}

	// Second attempt: project read succeeds -> decided file is written.
	testutil.FailErr(t, "second resume", services.FinishPythonChanges(ctx))
	got, err := os.ReadFile(filepath.Join(repoDir, "resumed.txt"))
	testutil.FailErr(t, "read resumed.txt", err)
	if string(got) != "saved-after-retry" {
		t.Fatalf("resumed.txt = %q, want saved-after-retry", got)
	}
	var remaining int
	testutil.FailErr(t, "count remaining step content", sqlDB.QueryRowContext(ctx, "SELECT count(content) FROM python_settlement_steps").Scan(&remaining))
	if remaining != 0 {
		t.Fatalf("expected 0 remaining step content after finish, got %d", remaining)
	}
}
