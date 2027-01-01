package promptloop_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Whether a call ran and what it did is one thing and whether its output may be
// delivered is another: a call that was cut off settles as interrupted whatever
// becomes of its output, and the row and the answer keep what every call did.
func TestRefusedOutputKeepsWhatTheCallDid(t *testing.T) {
	const partial, process = "partial-output-line", "shell-7"
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	tooLarge := strings.Repeat(partial+"\n", 2000)
	unusableStore := func(deps *promptloop.PromptLoopDeps) {
		deps.Context.Limits = func(context.Context, *api.Session) (settings.SessionLimits, error) {
			limits := settings.DefaultSessionLimits()
			limits.MaxIterations, limits.MaxToolResultBytes = 2, 16<<10
			return limits, nil
		}
		deps.Tools.DataDir = filepath.Join(t.TempDir(), "file")
		testutil.FailErr(t, "occupy the output folder", os.WriteFile(deps.Tools.DataDir, nil, 0o600))
	}
	refusal := func() *guidance.Refusal {
		return guidance.NewRefusal(policycode.ToolArgsInvalid, "the output was withheld").WithDetails(map[string]any{"rule": "withheld-output"}, nil)
	}
	stoppedCommand := func(tc tools.ToolContext) {
		tc.Effects.Out.CommandProgram = &api.CommandProgramReceipt{
			ID: "program", ParentReceiptID: tc.Invocation.ID, State: api.CommandProgramStateInterrupted, StopCode: policycode.ToolOwnerInterrupted.String(),
			Outputs: []api.CommandProgramOutputWindow{{Stream: "stdout", OutputPath: "$output/program.stdout"}},
		}
	}
	ranCommand := func(tc tools.ToolContext) {
		tc.Effects.Out.CommandProgram = &api.CommandProgramReceipt{
			ID: "program", ParentReceiptID: tc.Invocation.ID, State: api.CommandProgramStateCompleted, StatusCode: new(4711),
			Outputs: []api.CommandProgramOutputWindow{{Stream: "stdout", OutputPath: "$output/program.stdout"}},
		}
	}
	unscreened := func(command func(tools.ToolContext)) func(tools.ToolContext) {
		return func(tc tools.ToolContext) {
			command(tc)
			tc.Effects.Out.Command.DeliveryReject = &toolrejection.ToolReject{Code: policycode.CommandOutputScreenLimit, Data: map[string]any{"maximum": 8}}
		}
	}
	contentPolicy := func(deps *promptloop.PromptLoopDeps) {
		deps.Closeout.EvaluateContentAnchor = func(_ context.Context, _ *api.Session, anchor string, _ oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
			return refusal(), anchor == oar.AnchorContentToolResult
		}
	}
	toolPolicy := func(deps *promptloop.PromptLoopDeps) {
		deps.Tools.EnrichToolOutput = func(context.Context, *api.Session, string, map[string]any, string, guidance.ToolResultFacts, *api.ToolCompletion, int) (string, guidance.ToolResultFacts) {
			facts := refusal().Facts.WithOutcome(api.ToolResultOutcomeRejected)
			facts.ContentReplaced = true
			return refusal().Body, facts
		}
	}
	for _, way := range []struct {
		name string
		// completed is a call that ran to its end rather than one that was cut off.
		completed bool
		output    string
		err       error
		work      func(tools.ToolContext)
		deps      func(*promptloop.PromptLoopDeps)
		reason    policycode.Code
	}{
		{name: "output too large to keep", output: tooLarge, err: context.Canceled, deps: unusableStore, reason: policycode.ToolOutputSpillUnavailable},
		{name: "stopped command's output too large to keep", output: tooLarge, work: stoppedCommand, deps: unusableStore, reason: policycode.ToolOutputSpillUnavailable},
		{name: "content policy blocks the output", output: partial, err: context.Canceled, deps: contentPolicy, reason: policycode.ToolArgsInvalid},
		{name: "tool policy replaces the output", output: partial, err: context.Canceled, deps: toolPolicy, reason: policycode.ToolArgsInvalid},
		{name: "stopped command's output could not be screened", output: partial, work: unscreened(stoppedCommand), reason: policycode.CommandOutputScreenLimit},
		{name: "call cut off, output could not be screened", output: partial, err: context.Canceled, work: unscreened(func(tools.ToolContext) {}), reason: policycode.CommandOutputScreenLimit},
		{name: "completed, output too large to keep", completed: true, output: tooLarge, work: ranCommand, deps: unusableStore, reason: policycode.ToolOutputSpillUnavailable},
		{name: "completed, content policy blocks the output", completed: true, output: partial, work: ranCommand, deps: contentPolicy, reason: policycode.ToolArgsInvalid},
		{name: "completed, tool policy replaces the output", completed: true, output: partial, work: ranCommand, deps: toolPolicy, reason: policycode.ToolArgsInvalid},
		{name: "completed, output could not be screened", completed: true, output: partial, work: unscreened(ranCommand), reason: policycode.CommandOutputScreenLimit},
	} {
		t.Run(way.name, func(t *testing.T) {
			database := testdbfixture.Open(t, "interrupted-output.db")
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			recorder, sessions := invocation.NewSQLRecorder(database), store.NewSQL(database)
			sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			reg := toolstest.NewRegistry()
			testutil.FailErr(t, "register write", reg.Register("write", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
				tc.RecordChangedFile(ctx, filepath.Join(t.TempDir(), "notes.txt"))
				tc.Effects.Out.RecordChangedDatabase("sales.db")
				tc.Effects.Out.FileEdits = []api.FileEditSnapshot{{Path: "notes.txt", After: partial}}
				tc.Effects.Out.Process = &api.ToolProcessHandle{Handle: process, Running: true}
				if way.work != nil {
					way.work(tc)
				}
				return way.output, way.err
			}))
			deps := promptloop.StoreDeps(sessions)
			deps.Context.Limits = loopTestLimits(2)
			deps.Context.Tools = reg
			deps.Tools.Invocations = recorder
			deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: mockToolThenDone("run tool", []llm.MockToolCall{
				{ID: "call", Name: "write", Args: map[string]any{"path": "a.txt", "content": "hello"}},
			})})
			if way.deps != nil {
				way.deps(&deps)
			}
			_, err = promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
				SessionID: sess.ID, Session: sess, History: userHistory("run tool"), ProfileID: "implement",
			})
			testutil.FailErr(t, "run turn", err)

			receipts, err := recorder.ListSession(t.Context(), sess.ID)
			testutil.FailErr(t, "list receipts", err)
			if len(receipts) != 1 {
				t.Fatalf("receipts = %d, want 1", len(receipts))
			}
			rec := receipts[0]
			result := onlyToolResult(t, sessions, sess.ID)
			first := policycode.ToolOwnerInterrupted
			if way.completed {
				first = way.reason
				if rec.Status != api.InvocationStatusRejected || !rec.WasInvoked() || result.Outcome != api.ToolResultOutcomeRejected {
					t.Fatalf("receipt = %+v, result = %s, want the output refused and the call run", rec, result.Outcome)
				}
				if result.CommandProgram == nil || result.CommandProgram.StatusCode == nil || !strings.Contains(result.Content, "4711") {
					t.Fatalf("the exit status is lost: %+v\n%s", result.CommandProgram, result.Content)
				}
			} else if rec.Status != api.InvocationStatusInterrupted || rec.Invoked != nil || rec.Failure == nil ||
				rec.Failure.Code != policycode.ToolOwnerInterrupted.String() || rec.Failure.Retryable {
				t.Fatalf("receipt = %+v (failure %+v), want interrupted with the run unknown", rec, rec.Failure)
			} else if result.Outcome != api.ToolResultOutcomeError || len(result.Feedback) == 0 || result.Feedback[0].Details["call_run_unknown"] != true {
				t.Fatalf("result = %s %+v, want an interruption with the run unknown", result.Outcome, result.Feedback)
			}
			if result.PrimaryCode() != first.String() {
				t.Fatalf("codes = %v, want %s first", result.Codes, first)
			}
			if result.FilesChanged == nil || !*result.FilesChanged || result.Process == nil || result.Process.Handle != process {
				t.Fatalf("the row lost what the call did: files changed %v, process %+v", result.FilesChanged, result.Process)
			}
			if !slices.Contains(result.Codes, way.reason.String()) {
				t.Fatalf("codes = %v, want %s in the answer", result.Codes, way.reason)
			}
			said := way.reason.String()
			if way.reason == policycode.ToolArgsInvalid {
				said = refusal().Body
				if !slices.ContainsFunc(result.Feedback, func(item api.ToolFeedback) bool {
					return item.Code == way.reason.String() && item.Details["rule"] == "withheld-output"
				}) {
					t.Fatalf("the policy's details are lost: %+v", result.Feedback)
				}
			}
			// Output that was only too large to keep puts no doubt on the other text.
			if way.reason != policycode.ToolOutputSpillUnavailable {
				if program := result.CommandProgram; len(result.FileEdits) != 0 || program != nil && len(program.Outputs) != 0 {
					t.Fatalf("the output was withheld and the row still carries text: %+v %+v", result.FileEdits, program)
				}
			}
			for _, want := range []string{said, "notes.txt", "sales.db", process} {
				if !strings.Contains(result.Content, want) {
					t.Fatalf("the answer lacks %q:\n%s", want, result.Content)
				}
			}
			if strings.Contains(result.Content, partial) {
				t.Fatalf("refused output was delivered: %.200s", result.Content)
			}
		})
	}
}

// Files that a worker's result landed are changed files, also once the row no
// longer holds their text.
func TestPromotionCountsAsChangedFiles(t *testing.T) {
	const landed = "landed-file-text"
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	for _, promotion := range []*api.OverlayPromotion{
		{Files: []api.FileEditSnapshot{{Path: "a.go", After: landed}}},
		{FilesOmitted: 3},
	} {
		for _, withheld := range []bool{false, true} {
			t.Run(fmt.Sprintf("files=%d/withheld=%t", len(promotion.Files), withheld), func(t *testing.T) {
				database := testdbfixture.Open(t, "promotion.db")
				testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
				sessions := store.NewSQL(database)
				sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create session", err)
				reg := toolstest.NewRegistry()
				testutil.FailErr(t, "register promote_overlay", reg.Register("promote_overlay", func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
					tc.Effects.Out.OverlayPromotion = promotion
					return landed, nil
				}))
				deps := promptloop.StoreDeps(sessions)
				deps.Context.Limits = loopTestLimits(2)
				deps.Context.Tools = reg
				deps.Tools.Invocations = invocation.NewSQLRecorder(database)
				deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: mockToolThenDone("run tool", []llm.MockToolCall{
					{ID: "call", Name: "promote_overlay", Args: map[string]any{"overlay_id": "result-1"}},
				})})
				if withheld {
					deps.Closeout.EvaluateContentAnchor = func(_ context.Context, _ *api.Session, anchor string, _ oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
						return guidance.NewRefusal(policycode.ToolArgsInvalid, "the output was withheld"), anchor == oar.AnchorContentToolResult
					}
				}
				_, err = promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
					SessionID: sess.ID, Session: sess, History: userHistory("run tool"), ProfileID: "implement",
				})
				testutil.FailErr(t, "run turn", err)
				result := onlyToolResult(t, sessions, sess.ID)
				if !result.ChangedFiles() {
					t.Fatalf("the row says that no file changed: %+v", result)
				}
				if withheld && (strings.Contains(result.Content, landed) || len(result.OverlayPromotion.Files) != 0) {
					t.Fatalf("withheld text was delivered: %s %+v", result.Content, result.OverlayPromotion)
				}
			})
		}
	}
}

func onlyToolResult(t *testing.T, sessions *store.Repositories, sessionID string) *api.ToolResult {
	t.Helper()
	messages, err := sessions.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "read messages", err)
	var found *api.ToolResult
	for _, msg := range messages {
		if msg.ToolResult == nil {
			continue
		}
		if found != nil {
			t.Fatal("more than one tool result")
		}
		found = msg.ToolResult
	}
	if found == nil {
		t.Fatal("no tool result")
	}
	return found
}
