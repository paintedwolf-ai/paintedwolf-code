package toolexecution

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestApprovalResolutionPreservesUnresolvedTargets(t *testing.T) {
	root := t.TempDir()
	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Label: "folder", Path: root, IsPrimary: true}},
			ActiveRootID: "root"},
	}
	for _, worker := range []bool{false, true} {
		if worker {
			tc.Source.WorkerBranchRoot = t.TempDir()
		}
		for _, invalid := range []string{"../escape.txt", "@missing/file.txt", "nul\x00path"} {
			args := map[string]any{"paths": []string{"valid.txt", invalid}}
			got := ResolvedApprovalFiles("copy", args, tc)
			if len(got) != 2 || !filepath.IsAbs(got[0]) || got[1] != "" {
				t.Fatalf("worker=%t invalid=%q: partial resolution %v", worker, invalid, got)
			}
		}
	}
}

func TestApprovalPathPreservesLiteralDollarFilenameOutsideCwdAndPythonScript(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dashDir := filepath.Join(base, "dash")
	apiDir := filepath.Join(base, "api")
	literalDir := filepath.Join(dashDir, "$api")
	literalFile := filepath.Join(literalDir, "notes.txt")
	testutil.FailErr(t, "mkdir literal $api", os.MkdirAll(literalDir, 0o755))
	testutil.FailErr(t, "mkdir api", os.MkdirAll(apiDir, 0o755))
	testutil.FailErr(t, "write literal file", os.WriteFile(literalFile, []byte("literal\n"), 0o644))

	var tc tools.ToolContext
	tc.Source.Roots = []projectroot.RootRef{
		{ID: "r-dash", Label: "dash", Variable: "dash", Path: dashDir, IsPrimary: true},
		{ID: "r-api", Label: "api", Variable: "api", Path: apiDir},
	}
	tc.Source.ActiveRootID = "r-dash"

	// Generic structured path fields and socket paths keep literal "$api/notes.txt"
	// faithful to actual execution under the active root.
	approvalAbs, err := tools.ApprovalFilePath(tc, "$api/notes.txt")
	testutil.FailErr(t, "ApprovalFilePath literal $api/notes.txt", err)
	execResolved, err := projectpaths.ResolveRead(t.Context(), nil, tc, "$api/notes.txt")
	testutil.FailErr(t, "ResolveRead literal $api/notes.txt", err)
	if approvalAbs != execResolved.Abs || approvalAbs != literalFile {
		t.Fatalf("literal $api/notes.txt mismatch: approval=%q exec=%q want=%q", approvalAbs, execResolved.Abs, literalFile)
	}
	reviewed := ResolvedApprovalFiles("read", map[string]any{"path": "$api/notes.txt"}, tc)
	wantCanon := fspath.CanonicalPath(literalFile)
	if len(reviewed) != 1 || reviewed[0] != wantCanon {
		t.Fatalf("ResolvedApprovalFiles literal $api/notes.txt = %v, want [%q]", reviewed, wantCanon)
	}
	if sock := tools.SocketArgPath(tc, "$api/notes.txt"); sock != literalFile {
		t.Fatalf("SocketArgPath literal $api/notes.txt = %q, want %q", sock, literalFile)
	}

	// Only cwd and python script expand leading $name via ApprovalFolderVariablePath.
	scriptAbs, err := tools.ApprovalFolderVariablePath(tc, "$api/tools/check.py")
	testutil.FailErr(t, "ApprovalFolderVariablePath python script", err)
	if want := filepath.Join(apiDir, "tools", "check.py"); scriptAbs != want {
		t.Fatalf("ApprovalFolderVariablePath($api/tools/check.py) = %q, want %q", scriptAbs, want)
	}
}

type captureApprovalExplainer struct {
	seen []hitl.ProposedAction
}

func (c *captureApprovalExplainer) ExplainApproval(action hitl.ProposedAction) toolapproval.ApprovalExplanation {
	c.seen = append(c.seen, action)
	return toolapproval.ApprovalExplanation{}
}

func TestPythonAwaitApprovalBindsScriptCWDAndModulePresentation(t *testing.T) {
	t.Parallel()
	rootDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval temp root", err)
	subDir := filepath.Join(rootDir, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(subDir, 0o755))
	scriptPath := filepath.Join(subDir, "run.py")
	testutil.FailErr(t, "write script", os.WriteFile(scriptPath, []byte("print('ok')\n"), 0o600))

	newTC := func() tools.ToolContext {
		return tools.ToolContext{
			Source: tools.InvocationSource{
				Roots: []projectroot.RootRef{{
					ID:        "root-1",
					Label:     "main",
					Path:      rootDir,
					IsPrimary: true,
				}},
				ActiveRootID: "root-1",
			},
		}
	}

	t.Run("binds cwd and script and presents real script path", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
		capture := &captureApprovalExplainer{}
		exec.Approvals.SetApprovalExplainer(capture)

		tc := newTC()
		_, err := exec.Approvals.awaitApproval(
			t.Context(),
			"python",
			map[string]any{"cwd": "pkg", "script": "run.py"},
			&tc,
			nil,
			confine.Request{},
		)
		if err == nil {
			t.Fatal("expected checkpoint-not-configured error after explainer capture")
		}
		if len(capture.seen) != 1 {
			t.Fatalf("explainer calls = %d, want 1", len(capture.seen))
		}
		wantScript := filepath.ToSlash(scriptPath)
		wantCWD := filepath.ToSlash(subDir)
		if capture.seen[0].Presentation.Command != wantScript {
			t.Fatalf("Presentation.Command = %q, want %q", capture.seen[0].Presentation.Command, wantScript)
		}
		bound, ok := tc.Host.BoundPython.(*projectpaths.PythonBoundInvocation)
		if !ok || bound == nil || !bound.HasCWD || !bound.HasScript {
			t.Fatalf("BoundPython = %#v, want *projectpaths.PythonBoundInvocation with HasCWD and HasScript", tc.Host.BoundPython)
		}
		if bound.CWD.GuestPath != wantCWD {
			t.Fatalf("BoundPython.CWD.GuestPath = %q, want %q", bound.CWD.GuestPath, wantCWD)
		}
		if bound.Script.GuestPath != wantScript {
			t.Fatalf("BoundPython.Script.GuestPath = %q, want %q", bound.Script.GuestPath, wantScript)
		}
	})

	t.Run("presents module invocation when no script is provided", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
		capture := &captureApprovalExplainer{}
		exec.Approvals.SetApprovalExplainer(capture)

		tc := newTC()
		_, err := exec.Approvals.awaitApproval(
			t.Context(),
			"python",
			map[string]any{"module": "portablepython.help"},
			&tc,
			nil,
			confine.Request{},
		)
		if err == nil {
			t.Fatal("expected checkpoint-not-configured error after explainer capture")
		}
		if len(capture.seen) != 1 {
			t.Fatalf("explainer calls = %d, want 1", len(capture.seen))
		}
		if capture.seen[0].Presentation.Command != "-m portablepython.help" {
			t.Fatalf("Presentation.Command = %q, want %q", capture.seen[0].Presentation.Command, "-m portablepython.help")
		}
		bound, ok := tc.Host.BoundPython.(*projectpaths.PythonBoundInvocation)
		if !ok || bound == nil || bound.HasCWD || bound.HasScript {
			t.Fatalf("BoundPython = %#v, want non-nil *projectpaths.PythonBoundInvocation without CWD/Script for help module", tc.Host.BoundPython)
		}
	})
}

func TestPythonAwaitApprovalRejectsInvalidCWDAndScript(t *testing.T) {
	t.Parallel()
	rootDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval temp root", err)
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(rootDir, "pkg"), 0o755))

	newTC := func() tools.ToolContext {
		return tools.ToolContext{
			Source: tools.InvocationSource{
				Roots: []projectroot.RootRef{{
					ID:        "root-1",
					Label:     "main",
					Path:      rootDir,
					IsPrimary: true,
				}},
				ActiveRootID: "root-1",
			},
		}
	}

	t.Run("rejects outside cwd before reaching approval", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
		capture := &captureApprovalExplainer{}
		exec.Approvals.SetApprovalExplainer(capture)

		outsideDir := t.TempDir()
		tc := newTC()
		_, err := exec.Approvals.awaitApproval(
			t.Context(),
			"python",
			map[string]any{"cwd": outsideDir, "module": "pytest"},
			&tc,
			nil,
			confine.Request{},
		)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != "CWD_OUT_OF_SCOPE" {
			t.Fatalf("outside cwd err = %v, want *toolrejection.ToolReject with Code=CWD_OUT_OF_SCOPE", err)
		}
		if len(capture.seen) != 0 {
			t.Fatalf("explainer called %d times on invalid cwd, want 0", len(capture.seen))
		}
		if tc.Host.BoundPython != nil {
			t.Fatalf("BoundPython = %+v, want nil on cwd binding error", tc.Host.BoundPython)
		}
	})

	t.Run("rejects missing script before reaching approval", func(t *testing.T) {
		t.Parallel()
		exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
		capture := &captureApprovalExplainer{}
		exec.Approvals.SetApprovalExplainer(capture)

		tc := newTC()
		_, err := exec.Approvals.awaitApproval(
			t.Context(),
			"python",
			map[string]any{"cwd": "pkg", "script": "missing.py"},
			&tc,
			nil,
			confine.Request{},
		)
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code != "TOOL_ARGS_INVALID" {
			t.Fatalf("missing script err = %v, want *toolrejection.ToolReject with Code=TOOL_ARGS_INVALID", err)
		}
		reason, _ := rej.Data["reason"].(string)
		if !strings.Contains(reason, "missing.py") {
			t.Fatalf("missing script rejection reason = %q, want mention of missing.py", reason)
		}
		if len(capture.seen) != 0 {
			t.Fatalf("explainer called %d times on missing script, want 0", len(capture.seen))
		}
		if tc.Host.BoundPython != nil {
			t.Fatalf("BoundPython = %+v, want nil on script binding error", tc.Host.BoundPython)
		}
	})

	t.Run("enforces shared variable grammar and literal ./ before approval", func(t *testing.T) {
		t.Parallel()
		subRoot, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "eval temp subRoot", err)
		testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(subRoot, "pkg"), 0o755))
		testutil.FailErr(t, "mkdir literal $app", os.MkdirAll(filepath.Join(subRoot, "$app"), 0o755))
		litScript := filepath.Join(subRoot, "$app", "run.py")
		testutil.FailErr(t, "write literal script", os.WriteFile(litScript, []byte("pass\n"), 0o644))
		pkgScript := filepath.Join(subRoot, "pkg", "run.py")
		testutil.FailErr(t, "write pkg script", os.WriteFile(pkgScript, []byte("pass\n"), 0o644))

		richTC := func() tools.ToolContext {
			return tools.ToolContext{
				Source: tools.InvocationSource{
					Roots: []projectroot.RootRef{
						{ID: "root-1", Label: "App", Variable: "app", Path: subRoot, IsPrimary: true},
						{ID: "reserved", Label: "Dev", Variable: "dev", Path: "/dev/sub"},
					},
					ActiveRootID: "root-1",
				},
			}
		}

		// Invalid shell variable name and unavailable root reject before reaching explainer.
		for _, tcBad := range []struct {
			args     map[string]any
			wantCode string
		}{
			{map[string]any{"cwd": "${bad-name}", "module": "pytest"}, "CWD_OUT_OF_SCOPE"},
			{map[string]any{"cwd": "$1bad", "module": "pytest"}, "CWD_OUT_OF_SCOPE"},
			{map[string]any{"cwd": "${dev}", "module": "pytest"}, "CWD_OUT_OF_SCOPE"},
			{map[string]any{"cwd": "${app}/pkg", "script": "${bad-name}/run.py"}, "TOOL_ARGS_INVALID"},
			{map[string]any{"cwd": "${app}/pkg", "script": "$dev/run.py"}, "TOOL_ARGS_INVALID"},
		} {
			exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
			capture := &captureApprovalExplainer{}
			exec.Approvals.SetApprovalExplainer(capture)
			tc := richTC()
			_, err := exec.Approvals.awaitApproval(t.Context(), "python", tcBad.args, &tc, nil, confine.Request{})
			var rej *toolrejection.ToolReject
			if !errors.As(err, &rej) || rej.Code != tcBad.wantCode {
				t.Errorf("args=%v err=%v, want %s", tcBad.args, err, tcBad.wantCode)
			}
			if len(capture.seen) != 0 {
				t.Errorf("args=%v reached explainer %d times", tcBad.args, len(capture.seen))
			}
		}

		// Braced variable, literal cwd + ./run.py, and root cwd + literal ./$app/run.py
		// bind and reach approval with exact GuestPath values.
		for _, tcOK := range []struct {
			args        map[string]any
			wantCWD     string
			wantScript  string
		}{
			{
				args:       map[string]any{"cwd": "${app}/pkg", "script": "${app}/pkg/run.py"},
				wantCWD:    filepath.ToSlash(filepath.Join(subRoot, "pkg")),
				wantScript: filepath.ToSlash(pkgScript),
			},
			{
				args:       map[string]any{"cwd": "./$app", "script": "./run.py"},
				wantCWD:    filepath.ToSlash(filepath.Join(subRoot, "$app")),
				wantScript: filepath.ToSlash(litScript),
			},
			{
				args:       map[string]any{"cwd": ".", "script": "./$app/run.py"},
				wantCWD:    filepath.ToSlash(subRoot),
				wantScript: filepath.ToSlash(litScript),
			},
		} {
			exec := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
			capture := &captureApprovalExplainer{}
			exec.Approvals.SetApprovalExplainer(capture)
			tc := richTC()
			_, _ = exec.Approvals.awaitApproval(t.Context(), "python", tcOK.args, &tc, nil, confine.Request{})
			bound, ok := tc.Host.BoundPython.(*projectpaths.PythonBoundInvocation)
			if !ok || bound == nil || !bound.HasCWD || !bound.HasScript || bound.CWD.GuestPath != tcOK.wantCWD || bound.Script.GuestPath != tcOK.wantScript {
				t.Errorf("args=%v BoundPython=%#v, want CWD=%q Script=%q", tcOK.args, tc.Host.BoundPython, tcOK.wantCWD, tcOK.wantScript)
			}
			if len(capture.seen) != 1 || capture.seen[0].Presentation.Command != tcOK.wantScript {
				t.Errorf("args=%v explainer=%+v, want Command=%q", tcOK.args, capture.seen, tcOK.wantScript)
			}
		}
	})
}
