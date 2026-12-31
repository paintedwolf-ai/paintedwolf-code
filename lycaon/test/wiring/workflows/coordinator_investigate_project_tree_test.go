package workflows

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInvestigateCoordinatorWriteLandsOnProjectTree(t *testing.T) {
	var stage atomic.Int32
	mock := llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{
		Fallback: func(_ context.Context, snap llmtest.Snapshot) modelcall.Completion {
			if !strings.Contains(snap.LastUserMessage, "fix auth") {
				return modelcall.Completion{Content: "No action."}
			}
			switch stage.Add(1) {
			case 1:
				return modelcall.Completion{ToolCalls: []api.ToolCall{{
					ID: "r1", Name: "request_tools", Args: map[string]any{"need": "command and verify"},
				}}}
			case 2:
				return modelcall.Completion{ToolCalls: []api.ToolCall{{
					ID:   "w1",
					Name: "command",
					Args: map[string]any{"command": "printf '%s' 'package foo\n// investigate project write\n' > src/foo.go"},
				}}}
			case 3:
				return modelcall.Completion{ToolCalls: []api.ToolCall{{
					ID: "v1", Name: "verify", Args: map[string]any{"command": "true"},
				}}}
			case 4:
				return modelcall.Completion{ToolCalls: []api.ToolCall{{
					ID:   "p1",
					Name: "update_progress",
					Args: map[string]any{"update": []any{map[string]any{"id": "p1", "state": "done"}}},
				}}}
			default:
				return modelcall.Completion{Content: wiring.MockCoordinatorCloseoutMarkdown(
					"Updated src/foo.go in the project tree.", "src/foo.go",
				)}
			}
		},
	})
	h := wiring.BuildForTest(t, wiring.WithLLMClient(mock), wiring.WithDecider(decide.Absent{}))
	testutil.FailErr(t, "register verify fixture", h.ToolRegistry.Register(
		"verify",
		func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
			if tctx.Effects.Out != nil {
				tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
					Command: "true", ExitCode: 0, Verdict: api.SourceVerdictPassed,
				}
			}
			return `{"stages":[{"command":"true","exit_code":0}],"exit_code":0,"outcome":"passed"}`, nil
		},
	))
	h.Start(t)

	ctx := h.OwnerCtx(t, context.Background())
	dir := t.TempDir()
	testutil.FailErr(t, "create project overlay", os.MkdirAll(
		filepath.Join(dir, settingsoverlay.DirName()), 0o700,
	))
	testutil.FailErr(t, "write project approvals", os.WriteFile(
		filepath.Join(dir, settingsoverlay.DirName(), "approvals.yaml"),
		[]byte("rules:\n  - category: tool\n    pattern: write\n    effect: allow\n  - category: tool\n    pattern: verify\n    effect: allow\n"),
		0o600,
	))
	testutil.FailErr(t, "write project verify command", os.WriteFile(
		filepath.Join(dir, settingsoverlay.DirName(), "verify.yaml"), []byte("test: \"true\"\n"), 0o600,
	))
	testutil.FailErr(t, "create src", os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	projectDir := dir
	targetPath := filepath.Join(dir, "src", "foo.go")

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	h.Sessions.Manager.Verification.SetVerifyConfig(wiring.FixedVerifyConfig("true"))
	if sess.WorkspacePath != projectDir {
		t.Fatalf("ProjectDir = %q want %q", sess.WorkspacePath, projectDir)
	}
	wiring.AttachDefaultAmbient(t, h, ctx, sess.ID)
	// Coordinator writes require a progress checklist.
	h.SeedProgress(t, ctx, sess.ID)

	done := make(chan error, 1)
	promptCtx, cancelPrompt := context.WithCancel(ctx)
	promptExited := make(chan struct{})
	// The turn must end before harness teardown closes the app and restores
	// the staged config, or it keeps running into the next test.
	t.Cleanup(func() {
		cancelPrompt()
		h.Sessions.Manager.Runner.Execution.Cancel(sess.ID)
		<-promptExited
	})
	go func() {
		defer close(promptExited)
		_, promptErr := h.Sessions.Manager.Submissions.Prompt(promptCtx, sess.ID, "fix auth in src/foo.go")
		done <- promptErr
	}()
	hitlMgr, ok := h.Sessions.Checkpoints.(*hitl.Checkpoints)
	if !ok {
		t.Fatalf("checkpoint manager = %T, want *hitl.Checkpoints", h.Sessions.Checkpoints)
	}
	var checkpointID, onceOption string
	var promptErr error
	promptFinished := false
	testutil.WaitFor(t, "the prompt ends, answering its approvals", func() bool {
		select {
		case promptErr = <-done:
			promptFinished = true
			return true
		default:
		}
		pending, listErr := hitlMgr.ListPending(ctx, sess.ID, wiring.PtrKind(api.CheckpointKindToolApproval))
		if listErr != nil || len(pending) != 1 {
			return false
		}
		checkpointID = pending[0].ID
		if approval := pending[0].ToolApproval; approval != nil {
			for _, option := range approval.Plan.Options {
				if option.Rung == api.ApprovalOptionRungOnce && !option.Disabled {
					onceOption = option.ID
					break
				}
			}
		}
		return true
	})
	if checkpointID != "" {
		_, err = hitlMgr.Authority.ResolveApprovalOption(ctx, sess.ID, checkpointID, onceOption)
		testutil.FailErr(t, "approve verify fixture", err)
	}
	if !promptFinished {
		select {
		case promptErr = <-done:
		case <-t.Context().Done():
			pending, _ := hitlMgr.ListPending(ctx, sess.ID, wiring.PtrKind(api.CheckpointKindToolApproval))
			msgs, _ := h.Store.Transcript.GetMessages(ctx, sess.ID)
			t.Fatalf("prompt did not finish: stage=%d pending=%+v messages=%+v", stage.Load(), pending, msgs)
		}
	}
	testutil.FailErr(t, "Prompt", promptErr)
	var data []byte
	testutil.WaitFor(t, "the project file holds the write", func() bool {
		var readErr error
		data, readErr = os.ReadFile(targetPath)
		return readErr == nil && strings.Contains(string(data), "investigate project write")
	})

	state := h.Sessions.Manager.Workers.State.ForSession(ctx, sess)
	if len(state.PendingOverlayIDs) != 0 {
		t.Fatalf("PendingOverlayIDs = %v want empty", state.PendingOverlayIDs)
	}
	if len(h.Sessions.Manager.Promotion.Conflicts(sess.ID, sess.WorkspacePath, "src/foo.go")) > 0 {
		t.Fatal("merge reconcile must not open investigate product path without promote conflict")
	}

	jobs, err := h.Workers.Tasks.List(ctx, testdbseed.DefaultProjectID, api.WorkerStatusPending, api.WorkerStatusRunning)
	testutil.FailErr(t, "WorkerQueue.List", err)
	if len(jobs) != 0 {
		t.Fatalf("investigate coordinator write must not enqueue worker jobs: %+v", jobs)
	}
}
