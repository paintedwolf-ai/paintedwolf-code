package promptloop

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func runRealLoopCheckScenario(
	t *testing.T,
	completions []*modelcall.Completion,
	verifyHandler func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error),
	editHandler func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error),
	readHandler func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error),
) []api.Message {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(root, "store.db"))
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, root)
	repos := store.NewSQL(sqlDB)
	recorder := invocation.NewSQLRecorder(sqlDB)

	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	exec, err := repos.Turns.BeginTurn(ctx, store.TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn", err)

	reg := toolstest.NewRegistry()
	if verifyHandler != nil {
		testutil.FailErr(t, "register verify", reg.Register("command", verifyHandler))
	}
	if editHandler != nil {
		testutil.FailErr(t, "register edit", reg.Register("edit", editHandler))
	}
	if readHandler != nil {
		testutil.FailErr(t, "register read", reg.Register("read", readHandler))
	}

	deps := StoreDeps(repos)
	deps.Model.LLM = &softStopSequenceLLM{completions: completions}
	deps.Context.Policy = &recordingToolPolicy{}
	deps.Context.Tools = reg
	deps.Tools.Invocations = recorder

	userMsg := api.Message{Role: api.MessageRoleUser, Content: "Run check."}
	_, err = NewPromptLoopForTest(deps).Run(ctx, PromptRunInput{
		SessionID: sess.ID, Session: sess, TurnID: exec.Turn.ID, AttemptID: exec.Attempt.ID,
		History:   []api.Message{userMsg},
		ProfileID: "implement",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: sess.ProjectID},
			Source:   tools.InvocationSource{WorkerBranchRoot: root},
		},
	})
	testutil.FailErr(t, "run prompt loop", err)

	window, err := inject.ReadExecutionStateWindow(ctx, repos.Transcript.ReadMessageWindow, sess.ID)
	testutil.FailErr(t, "read execution state window", err)
	return window
}

func TestRealLoopCheckResolutionByTimestamp(t *testing.T) {
	const (
		rootDigestA = "root-digest-a"
		rootDigestB = "root-digest-b"
	)
	checkArgs := map[string]any{"command": "go test ./...", "cwd": ".", "verification": true}
	anchorReg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	t.Cleanup(anchor.SetAnchorsFor(func(context.Context, string) *anchor.Registry { return anchorReg }))
	renderer := promptstest.InjectRenderer(t)

	findReceipt := func(t *testing.T, history []api.Message, callID string) *api.InvocationReceipt {
		t.Helper()
		for i := range history {
			if history[i].ToolResult != nil && history[i].ToolResult.ToolCallID == callID && history[i].ToolResult.Invocation != nil {
				return history[i].ToolResult.Invocation
			}
		}
		t.Fatalf("missing invocation receipt for tool call %q", callID)
		return nil
	}

	t.Run("fails_edit_passes_is_cleared", func(t *testing.T) {
		var verifyCalls atomic.Int32
		history := runRealLoopCheckScenario(t,
			[]*modelcall.Completion{
				{ToolCalls: []api.ToolCall{{ID: "c-fail", Name: "command", Args: checkArgs}}},
				{ToolCalls: []api.ToolCall{{ID: "c-edit", Name: "edit", Args: map[string]any{"path": "a.go"}}}},
				{ToolCalls: []api.ToolCall{{ID: "c-pass", Name: "command", Args: checkArgs}}},
				{Content: "Done."},
			},
			func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
				if verifyCalls.Add(1) == 1 {
					tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
						SourceRevision:   "sha256:content-fail-1",
						SourceRootDigest: rootDigestA,
						Verdict:          api.SourceVerdictFailed,
					}
					return "FAIL", nil
				}
				tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
					SourceRevision:   "sha256:content-pass-2",
					SourceRootDigest: rootDigestA,
					Verdict:          api.SourceVerdictPassed,
				}
				return "PASS", nil
			},
			func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
				return "edited", nil
			},
			nil,
		)
		if r := findReceipt(t, history, "c-fail"); r.SourceVerdict != api.SourceVerdictFailed {
			t.Fatalf("c-fail verdict = %q, want failed", r.SourceVerdict)
		}
		if r := findReceipt(t, history, "c-pass"); r.SourceVerdict != api.SourceVerdictPassed {
			t.Fatalf("c-pass verdict = %q, want passed", r.SourceVerdict)
		}
		msg := inject.RenderExecutionStateMessage(t.Context(), renderer, "sess-check", history, "")
		if msg.Content != "" {
			t.Fatalf("expected failed check cleared after edit and passing rerun, got reminder:\n%s", msg.Content)
		}
	})

	t.Run("fails_read_passes_is_cleared", func(t *testing.T) {
		var verifyCalls atomic.Int32
		history := runRealLoopCheckScenario(t,
			[]*modelcall.Completion{
				{ToolCalls: []api.ToolCall{{ID: "c-fail", Name: "command", Args: checkArgs}}},
				{ToolCalls: []api.ToolCall{{ID: "c-read", Name: "read", Args: map[string]any{"path": "a.go"}}}},
				{ToolCalls: []api.ToolCall{{ID: "c-pass", Name: "command", Args: checkArgs}}},
				{Content: "Done."},
			},
			func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
				if verifyCalls.Add(1) == 1 {
					tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
						SourceRevision:   "sha256:content-fail-1",
						SourceRootDigest: rootDigestA,
						Verdict:          api.SourceVerdictFailed,
					}
					return "FAIL", nil
				}
				tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
					SourceRevision:   "sha256:content-pass-1",
					SourceRootDigest: rootDigestA,
					Verdict:          api.SourceVerdictPassed,
				}
				return "PASS", nil
			},
			nil,
			func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
				return "file contents", nil
			},
		)
		if r := findReceipt(t, history, "c-fail"); r.SourceVerdict != api.SourceVerdictFailed {
			t.Fatalf("c-fail verdict = %q, want failed", r.SourceVerdict)
		}
		if r := findReceipt(t, history, "c-pass"); r.SourceVerdict != api.SourceVerdictPassed {
			t.Fatalf("c-pass verdict = %q, want passed", r.SourceVerdict)
		}
		msg := inject.RenderExecutionStateMessage(t.Context(), renderer, "sess-check", history, "")
		if msg.Content != "" {
			t.Fatalf("expected failed check cleared after read and passing rerun, got reminder:\n%s", msg.Content)
		}
	})

	t.Run("pass_started_before_failed_run_settled_is_not_cleared", func(t *testing.T) {
		var verifyCalls atomic.Int32
		history := runRealLoopCheckScenario(t,
			[]*modelcall.Completion{
				{ToolCalls: []api.ToolCall{{ID: "c-fail", Name: "command", Args: checkArgs}}},
				{ToolCalls: []api.ToolCall{{ID: "c-pass", Name: "command", Args: checkArgs}}},
				{Content: "Done."},
			},
			func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
				if verifyCalls.Add(1) == 1 {
					tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
						SourceRevision:   "sha256:content-fail",
						SourceRootDigest: rootDigestA,
						Verdict:          api.SourceVerdictFailed,
					}
					return "FAIL", nil
				}
				tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
					SourceRevision:   "sha256:content-pass",
					SourceRootDigest: rootDigestA,
					Verdict:          api.SourceVerdictPassed,
				}
				return "PASS", nil
			},
			nil,
			nil,
		)
		failReceipt := findReceipt(t, history, "c-fail")
		passReceipt := findReceipt(t, history, "c-pass")
		if failReceipt.SettledAt == nil {
			t.Fatal("real-loop failed check receipt missing settled_at")
		}
		// Simulate an overlapping pass that started before the failed run settled.
		passReceipt.StartedAt = failReceipt.SettledAt.Add(-time.Second)

		msg := inject.RenderExecutionStateMessage(t.Context(), renderer, "sess-check", history, "")
		if msg.Content == "" {
			t.Fatal("expected pass started before failed check settled to keep failure reminder live")
		}
	})

	t.Run("pass_started_before_edit_settled_is_not_cleared", func(t *testing.T) {
		var verifyCalls atomic.Int32
		history := runRealLoopCheckScenario(t,
			[]*modelcall.Completion{
				{ToolCalls: []api.ToolCall{{ID: "c-fail", Name: "command", Args: checkArgs}}},
				{ToolCalls: []api.ToolCall{{ID: "c-edit", Name: "edit", Args: map[string]any{"path": "a.go"}}}},
				{ToolCalls: []api.ToolCall{{ID: "c-pass", Name: "command", Args: checkArgs}}},
				{Content: "Done."},
			},
			func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
				if verifyCalls.Add(1) == 1 {
					tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
						SourceRevision:   "sha256:content-fail",
						SourceRootDigest: rootDigestA,
						Verdict:          api.SourceVerdictFailed,
					}
					return "FAIL", nil
				}
				tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
					SourceRevision:   "sha256:content-pass",
					SourceRootDigest: rootDigestA,
					Verdict:          api.SourceVerdictPassed,
				}
				return "PASS", nil
			},
			func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
				return "edited", nil
			},
			nil,
		)
		failReceipt := findReceipt(t, history, "c-fail")
		editReceipt := findReceipt(t, history, "c-edit")
		passReceipt := findReceipt(t, history, "c-pass")
		if failReceipt.SettledAt == nil || editReceipt.SettledAt == nil {
			t.Fatal("real-loop fail/edit receipt missing settled_at")
		}
		// Place edit settlement strictly after fail settlement, and start pass strictly
		// between fail settlement and edit settlement so only the edit-settled rule blocks clearing.
		editSettled := failReceipt.SettledAt.Add(2 * time.Second)
		editReceipt.SettledAt = &editSettled
		passReceipt.StartedAt = failReceipt.SettledAt.Add(time.Second)

		msg := inject.RenderExecutionStateMessage(t.Context(), renderer, "sess-check", history, "")
		if msg.Content == "" {
			t.Fatal("expected pass started before edit settled to keep failure reminder live")
		}
	})

	t.Run("another_root_is_not_cleared", func(t *testing.T) {
		var verifyCalls atomic.Int32
		history := runRealLoopCheckScenario(t,
			[]*modelcall.Completion{
				{ToolCalls: []api.ToolCall{{ID: "c-fail", Name: "command", Args: checkArgs}}},
				{ToolCalls: []api.ToolCall{{ID: "c-pass", Name: "command", Args: checkArgs}}},
				{Content: "Done."},
			},
			func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
				if verifyCalls.Add(1) == 1 {
					tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
						SourceRevision:   "sha256:content-fail",
						SourceRootDigest: rootDigestA,
						Verdict:          api.SourceVerdictFailed,
					}
					return "FAIL", nil
				}
				tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
					SourceRevision:   "sha256:content-pass",
					SourceRootDigest: rootDigestB,
					Verdict:          api.SourceVerdictPassed,
				}
				return "PASS", nil
			},
			nil,
			nil,
		)
		msg := inject.RenderExecutionStateMessage(t.Context(), renderer, "sess-check", history, "")
		if msg.Content == "" {
			t.Fatal("expected pass on another root to keep failure reminder live")
		}
	})
}
