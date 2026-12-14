package toolexecution

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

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
			Source: tools.SourceContext{
				WorkspaceRoots: []projectroot.Root{{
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
		if capture.seen[0].Presentation.Command != scriptPath {
			t.Fatalf("Presentation.Command = %q, want %q", capture.seen[0].Presentation.Command, scriptPath)
		}
		if tc.Host.BoundPython == nil || !tc.Host.BoundPython.HasCWD || !tc.Host.BoundPython.HasScript {
			t.Fatalf("BoundPython = %+v, want HasCWD and HasScript", tc.Host.BoundPython)
		}
		if tc.Host.BoundPython.CWD.HostPath != subDir {
			t.Fatalf("BoundPython.CWD.HostPath = %q, want %q", tc.Host.BoundPython.CWD.HostPath, subDir)
		}
		if tc.Host.BoundPython.Script.HostPath != scriptPath {
			t.Fatalf("BoundPython.Script.HostPath = %q, want %q", tc.Host.BoundPython.Script.HostPath, scriptPath)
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
		if tc.Host.BoundPython == nil || tc.Host.BoundPython.HasCWD || tc.Host.BoundPython.HasScript {
			t.Fatalf("BoundPython = %+v, want non-nil without CWD/Script for help module", tc.Host.BoundPython)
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
			Source: tools.SourceContext{
				WorkspaceRoots: []projectroot.Root{{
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
}
