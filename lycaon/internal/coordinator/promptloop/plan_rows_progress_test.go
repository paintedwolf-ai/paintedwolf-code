package promptloop_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type executorRegistry struct {
	*tools.DefaultRegistry
	exec *toolexecution.Executor
}

func (r executorRegistry) Run(ctx context.Context, name string, args map[string]any, tctx tools.ToolContext) (string, error) {
	return r.exec.Invoke(ctx, name, args, tctx)
}

func newPlanCommandRegistry(t *testing.T, handler tools.ToolHandler) tools.ToolRegistry {
	t.Helper()
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("missing command contract")
	}
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register command", reg.RegisterDefinition(tools.Definition{
		Meta:     tools.ToolMeta{Name: "command", ArgsSchema: map[string]any{"type": "object"}},
		Contract: contract,
		Handler:  handler,
	}))
	exec := toolexecution.NewExecutor(nil, reg, "coordinator")
	exec.Records.SetWrites(toolexecution.RecordWrites{Store: &recordcommits.Store{}})
	return executorRegistry{DefaultRegistry: reg, exec: exec}
}

type scriptedPlanLLM struct {
	turns [][]api.ToolCall
	step  int
}

func (c *scriptedPlanLLM) Complete(ctx context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.step >= len(c.turns) {
		return &modelcall.Completion{Content: "Done."}, nil
	}
	calls := c.turns[c.step]
	c.step++
	return &modelcall.Completion{ToolCalls: calls}, nil
}

func (c *scriptedPlanLLM) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	ch := make(chan modelcall.StreamChunk)
	go func() {
		defer close(ch)
		comp, err := c.Complete(ctx, req)
		if err != nil {
			return
		}
		ch <- modelcall.StreamChunk{Content: comp.Content, ToolCalls: comp.ToolCalls, Done: true}
	}()
	return ch, nil
}

func TestPlanRowOutcomesAdvanceWorkThroughPromptLoop(t *testing.T) {
	ctx := t.Context()
	projectFile := filepath.Join(t.TempDir(), "main.go")
	surveyArgs := map[string]any{"path": "README.md"}

	cases := []struct {
		name        string
		status      recordcommits.Status
		outcome     progress.WriteOutcome
		changeFile  bool
		wantAdvance bool
	}{
		{
			name:        "rows only added",
			status:      recordcommits.StatusApplied,
			outcome:     progress.WriteAdded,
			wantAdvance: false,
		},
		{
			name:        "rows only renamed",
			status:      recordcommits.StatusApplied,
			outcome:     progress.WriteUpdated,
			wantAdvance: false,
		},
		{
			name:        "rows unchanged",
			status:      recordcommits.StatusUnchanged,
			outcome:     progress.WriteUnchanged,
			wantAdvance: false,
		},
		{
			name:        "one row completed",
			status:      recordcommits.StatusApplied,
			outcome:     progress.WriteCompleted,
			wantAdvance: true,
		},
		{
			name:        "row added and file changed in one command",
			status:      recordcommits.StatusApplied,
			outcome:     progress.WriteAdded,
			changeFile:  true,
			wantAdvance: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guard := loopguard.NewMemoryDoomLoopGuard()
			msgStore := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := msgStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			// Seed a prior read so we can observe whether the plan command renews
			// repetition context in the real doom-loop guard.
			testutil.FailErr(t, "seed prior read", guard.RecordAttempt(ctx, sess.ID, "resp-0", "read", surveyArgs, nil, false))

			reg := newPlanCommandRegistry(t, func(ctx context.Context, _ map[string]any, call tools.ToolContext) (string, error) {
				if call.Host.RecordRequests == nil {
					t.Fatal("executor did not bind RecordRequests")
				}
				if tc.changeFile {
					call.RecordChangedFile(ctx, projectFile)
				}
				changed := tc.outcome != progress.WriteUnchanged
				call.Host.RecordRequests.Applied(recordcommits.Record{
					Key: recordcommits.Key{OperationID: "plan-op", Position: 0},
					CommitOutcome: &recordcommits.Outcome{
						Status: tc.status,
						Rows: []recordcommits.RowResult{{
							Relation: recordrelations.Plan,
							RowID:    "p1",
							Changed:  changed,
							Outcome:  string(tc.outcome),
						}},
					},
				})
				return "ok", nil
			})

			client := &scriptedPlanLLM{
				turns: [][]api.ToolCall{{
					{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "plan-write"}},
				}},
			}
			deps := promptloop.StoreDeps(msgStore)
			deps.Model.LLM = client
			deps.Context.Tools = reg
			deps.Context.Policy = &recordingToolPolicy{}
			deps.Nudges.DoomLoop = guard

			loop := promptloop.NewPromptLoopForTest(deps)
			res, err := loop.Run(ctx, promptloop.PromptRunInput{
				SessionID: sess.ID,
				Session:   sess,
				History:   userHistory("update plan"),
				ProfileID: "coordinator",
				ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"}},
			})
			testutil.FailErr(t, "loop.Run", err)
			if res.LastAssistantContent != "Done." {
				t.Fatalf("last content = %q, want %q", res.LastAssistantContent, "Done.")
			}

			allowed, count, _, err := guard.Check(ctx, sess.ID, "resp-after", "read", surveyArgs, false, nil)
			testutil.FailErr(t, "check prior read count", err)
			if !allowed {
				t.Fatalf("unexpected block on prior read")
			}
			wantCount := 1
			if tc.wantAdvance {
				wantCount = 0
			}
			if count != wantCount {
				t.Fatalf("prior read repeat count after command = %d, want %d (wantAdvance=%v)", count, wantCount, tc.wantAdvance)
			}
		})
	}
}

func TestFirstPlanOfChatGetsNoRepetitionNotice(t *testing.T) {
	ctx := t.Context()
	guard := loopguard.NewMemoryDoomLoopGuard()
	msgStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := msgStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	reg := newPlanCommandRegistry(t, func(_ context.Context, _ map[string]any, call tools.ToolContext) (string, error) {
		call.Host.RecordRequests.Applied(recordcommits.Record{
			Key: recordcommits.Key{OperationID: "first-plan", Position: 0},
			CommitOutcome: &recordcommits.Outcome{
				Status: recordcommits.StatusApplied,
				Rows: []recordcommits.RowResult{{
					Relation: recordrelations.Plan,
					RowID:    "p1",
					Changed:  true,
					Outcome:  string(progress.WriteAdded),
				}},
			},
		})
		return "plan created", nil
	})

	client := &scriptedPlanLLM{
		turns: [][]api.ToolCall{{
			{ID: uuid.NewString(), Name: "command", Args: map[string]any{"command": "INSERT INTO plan (label) VALUES ('Step 1')"}},
		}},
	}
	var doomRejects int
	var observedCounts []int
	deps := promptloop.StoreDeps(msgStore)
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.Policy = &recordingToolPolicy{}
	deps.Nudges.DoomLoop = guard
	deps.Nudges.FormatDoomLoopReject = func(_ context.Context, _, tool string, _ map[string]any, count int, _ string) (*guidance.Refusal, error) {
		doomRejects++
		return guidance.NewRefusal(policycode.DoomLoopRepeat, fmt.Sprintf("repeated %s %d times", tool, count)), nil
	}
	deps.Tools.EnrichToolOutput = func(_ context.Context, _ *api.Session, _ string, _ map[string]any, output string, facts guidance.ToolResultFacts, _ *api.ToolCompletion, doomCompletionCountAfter int) (string, guidance.ToolResultFacts) {
		observedCounts = append(observedCounts, doomCompletionCountAfter)
		return output, facts
	}

	loop := promptloop.NewPromptLoopForTest(deps)
	res, err := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   userHistory("make a plan"),
		ProfileID: "coordinator",
		ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"}},
	})
	testutil.FailErr(t, "loop.Run", err)
	if res.LastAssistantContent != "Done." {
		t.Fatalf("last content = %q, want %q", res.LastAssistantContent, "Done.")
	}
	if doomRejects != 0 {
		t.Fatalf("first plan triggered %d doom-loop notices, want 0", doomRejects)
	}
	if len(observedCounts) != 1 || observedCounts[0] != 1 {
		t.Fatalf("observed completion counts = %v, want [1] (no repetition)", observedCounts)
	}
}
