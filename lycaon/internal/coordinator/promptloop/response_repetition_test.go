package promptloop_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBatchRejectionsEscalateOnlyAcrossResponses(t *testing.T) {
	for _, beforeInvoke := range []bool{true, false} {
		name := "invoked"
		if beforeInvoke {
			name = "pre-invoke"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			guard := loopguard.NewMemoryDoomLoopGuard()
			messages := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := messages.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			client := &varyingArgsToolClient{batchSize: 5, stopAfter: 3}
			deps := promptloop.StoreDeps(messages)
			deps.Model.LLM, deps.Context.Tools, deps.Context.Policy, deps.Nudges.DoomLoop = client, toolstest.NewRegistry(), &recordingToolPolicy{}, guard
			refusal := func() error {
				return guidance.NewRefusal(policycode.ToolNotOffered, "schema not loaded").WithCause(&toolrejection.ToolReject{Code: policycode.ToolNotOffered, FailureClass: api.FailureClassPolicyRejection})
			}
			var hookCalls, handlerCalls int
			if beforeInvoke {
				testutil.FailErr(t, "register command tool", deps.Context.Tools.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
					handlerCalls++
					return "ok", nil
				}))
				deps.Tools.BeforeToolRun = func(context.Context, *api.Session, []api.Message, string, map[string]any) (string, bool, error) {
					hookCalls++
					return "", false, refusal()
				}
			} else {
				testutil.FailErr(t, "register rejecting tool", deps.Context.Tools.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
					handlerCalls++
					return "", refusal()
				}))
			}
			var mu sync.Mutex
			var counts []int
			var codes []policycode.Code
			deps.Nudges.EscalateRepeatedCode = func(_ context.Context, sessionID, tool string, original *guidance.Refusal) *guidance.Refusal {
				count := guard.CodeRejectResponses(sessionID, tool, original.Code().String())
				mu.Lock()
				counts = append(counts, count)
				codes = append(codes, original.Code())
				mu.Unlock()
				return nil
			}
			_, err = promptloop.NewPromptLoopForTest(deps).Run(ctx, promptloop.PromptRunInput{SessionID: sess.ID, Session: sess, History: userHistory("inspect portraits"), ProfileID: "coordinator", ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}}})
			testutil.FailErr(t, "run batched rejections", err)
			if beforeInvoke && (hookCalls != 15 || handlerCalls != 0) {
				t.Fatalf("pre-invoke hookCalls=%d handlerCalls=%d, want 15 and 0", hookCalls, handlerCalls)
			}
			if !beforeInvoke && handlerCalls != 15 {
				t.Fatalf("invoked handlerCalls=%d, want 15", handlerCalls)
			}
			if len(counts) != 15 {
				t.Fatalf("recorded counts = %v, want 15 rejected calls", counts)
			}
			for i, count := range counts {
				if codes[i] != policycode.ToolNotOffered {
					t.Fatalf("call %d: code = %s, want %s", i, codes[i], policycode.ToolNotOffered)
				}
				if want := i/5 + 1; count != want {
					t.Fatalf("call %d: responses = %d, want %d", i, count, want)
				}
			}
		})
	}
}

func TestOfferedSchemaResolvesEarlierLoadingRejections(t *testing.T) {
	ctx := t.Context()
	guard := loopguard.NewMemoryDoomLoopGuard()
	messages := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := messages.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	args := map[string]any{"path": "portrait.svg"}
	for response := range loopguard.DoomLoopMaxAttempts {
		testutil.FailErr(t, "seed missing schema", guard.RecordAttempt(ctx, sess.ID, fmt.Sprint(response), "restore_version", args, &api.InvocationFailure{Code: "TOOL_NOT_OFFERED"}, false))
	}
	deps := promptloop.StoreDeps(messages)
	deps.Context.Tools, deps.Context.Policy, deps.Nudges.DoomLoop = toolstest.NewRegistry(), &recordingToolPolicy{}, guard
	deps.Context.LoadedTools = workersLoaded
	invoked := 0
	testutil.FailErr(t, "register loaded tool", deps.Context.Tools.Register("restore_version", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		invoked++
		return "Restored.", nil
	}))
	deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".*", FollowUpText: "Restored.", ToolCalls: []llm.MockToolCall{{ID: "restore-svg", Name: "restore_version", Args: args}}}}})
	_, err = promptloop.NewPromptLoopForTest(deps).Run(ctx, promptloop.PromptRunInput{SessionID: sess.ID, Session: sess, History: userHistory("restore the drawing"), ProfileID: "implementer", ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}}})
	testutil.FailErr(t, "run after loading", err)
	if invoked != 1 {
		t.Fatalf("loaded tool invoked %d times, want once", invoked)
	}
}

type scriptedToolSequenceClient struct {
	turns [][]api.ToolCall
	index int
}

func (c *scriptedToolSequenceClient) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !req.ToolsCallable() || c.index >= len(c.turns) {
		return &modelcall.Completion{Content: "Done checking terminal."}, nil
	}
	calls := c.turns[c.index]
	c.index++
	return &modelcall.Completion{ToolCalls: calls}, nil
}

func (c *scriptedToolSequenceClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	ch := make(chan modelcall.StreamChunk, 1)
	comp, err := c.Complete(ctx, req)
	if err != nil {
		close(ch)
		return ch, err
	}
	ch <- modelcall.StreamChunk{Content: comp.Content, ToolCalls: comp.ToolCalls, Done: true}
	close(ch)
	return ch, nil
}

func TestTerminalSendResetsRepeatedReadDoomLoopWithoutFileChange(t *testing.T) {
	runScenario := func(t *testing.T, sendInput bool) (readsInvoked, sendsInvoked, doomRejects int) {
		t.Helper()
		ctx := t.Context()
		guard := loopguard.NewMemoryDoomLoopGuard()
		messages := storetest.New(t, testdbseed.DefaultProjectID)
		sess, err := messages.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		reg := toolstest.NewRegistry()
		readArgs := map[string]any{"session_id": "term-1"}
		sendArgs := map[string]any{"session_id": "term-1", "keys": []any{"Enter"}}
		testutil.FailErr(t, "register terminal_read", reg.Register("terminal_read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			readsInvoked++
			return "prompt> ", nil
		}))
		testutil.FailErr(t, "register terminal_send", reg.Register("terminal_send", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			sendsInvoked++
			return "sent", nil
		}))

		var turns [][]api.ToolCall
		for i := range loopguard.DoomLoopMaxAttempts {
			turns = append(turns, []api.ToolCall{{
				ID:   fmt.Sprintf("read-%d", i+1),
				Name: "terminal_read",
				Args: readArgs,
			}})
		}
		if sendInput {
			turns = append(turns, []api.ToolCall{{
				ID:   "send-1",
				Name: "terminal_send",
				Args: sendArgs,
			}})
		}
		turns = append(turns, []api.ToolCall{{
			ID:   "read-final",
			Name: "terminal_read",
			Args: readArgs,
		}})

		deps := promptloop.StoreDeps(messages)
		deps.Model.LLM = &scriptedToolSequenceClient{turns: turns}
		deps.Context.Limits = func(context.Context, *api.Session) (settings.SessionLimits, error) {
			lim := settings.DefaultSessionLimits()
			lim.MaxIterations = loopguard.DoomLoopMaxAttempts + 8
			return lim, nil
		}
		deps.Context.Tools = reg
		deps.Context.Policy = &fixedToolPolicy{metas: []tools.ToolMeta{
			{Name: "terminal_read", ArgsSchema: map[string]any{"type": "object"}},
			{Name: "terminal_send", ArgsSchema: map[string]any{"type": "object"}},
		}}
		deps.Context.LoadedTools = func(string) map[string]bool {
			return map[string]bool{"terminal_read": true, "terminal_send": true}
		}
		deps.Nudges.DoomLoop = guard
		deps.Nudges.FormatDoomLoopReject = func(_ context.Context, _, tool string, _ map[string]any, count int, _ string) (*guidance.Refusal, error) {
			doomRejects++
			return guidance.NewRefusal(policycode.DoomLoopRepeat, fmt.Sprintf("repeated %s %d times", tool, count)), nil
		}

		_, err = promptloop.NewPromptLoopForTest(deps).Run(ctx, promptloop.PromptRunInput{
			SessionID: sess.ID,
			Session:   sess,
			History:   userHistory("interact with terminal"),
			ProfileID: "coordinator",
			ToolCtx:   tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
		})
		testutil.FailErr(t, "run terminal prompt loop", err)
		return readsInvoked, sendsInvoked, doomRejects
	}

	t.Run("blocked without terminal_send", func(t *testing.T) {
		reads, sends, rejects := runScenario(t, false)
		if sends != 0 || reads != loopguard.DoomLoopMaxAttempts || rejects != 1 {
			t.Fatalf("without terminal_send: reads=%d sends=%d rejects=%d, want reads=%d sends=0 rejects=1",
				reads, sends, rejects, loopguard.DoomLoopMaxAttempts)
		}
	})

	t.Run("reset by successful terminal_send", func(t *testing.T) {
		reads, sends, rejects := runScenario(t, true)
		if sends != 1 || reads != loopguard.DoomLoopMaxAttempts+1 || rejects != 0 {
			t.Fatalf("with terminal_send: reads=%d sends=%d rejects=%d, want reads=%d sends=1 rejects=0",
				reads, sends, rejects, loopguard.DoomLoopMaxAttempts+1)
		}
	})
}

// Only a call that may have changed something answers a refusal, whatever ran between
// the identical refused calls.
func TestOnlyAChangeBetweenIdenticalRefusalsRenewsThem(t *testing.T) {
	unchanged := func(tc tools.ToolContext, known bool) { tc.Effects.Out.Command.ChangedNothing = known }
	refusal := guidance.NewRefusal(policycode.SandboxTryWriteRoot, "outside the folder").WithCause(&toolrejection.ToolReject{Code: policycode.SandboxTryWriteRoot, FailureClass: api.FailureClassPolicyRejection})
	for _, tc := range []struct {
		name, tool string
		run        func(tools.ToolContext) (string, error)
		renews     bool
	}{
		{name: "reading tool", tool: "terminal_read", run: func(tools.ToolContext) (string, error) { return "prompt> ", nil }},
		{name: "command that changed nothing", tool: "command", run: func(tc tools.ToolContext) (string, error) { unchanged(tc, true); return "a.go", nil }},
		{name: "refused command", tool: "command", run: func(tools.ToolContext) (string, error) { return "", refusal }},
		{name: "command that may have changed something", tool: "command", run: func(tc tools.ToolContext) (string, error) { unchanged(tc, false); return "", nil }, renews: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			messages := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := messages.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			refused, stopped := 0, 0
			reg := toolstest.NewRegistry()
			testutil.FailErr(t, "register the command", reg.Register("command", func(_ context.Context, args map[string]any, toolCtx tools.ToolContext) (string, error) {
				if args["command"] != "touch /x" {
					return tc.run(toolCtx)
				}
				refused++
				return "", refusal
			}))
			testutil.FailErr(t, "register the reading tool", reg.Register("terminal_read", func(_ context.Context, _ map[string]any, toolCtx tools.ToolContext) (string, error) {
				return tc.run(toolCtx)
			}))
			const rounds = loopguard.DoomLoopMaxSameCodeRejects + 1
			var turns [][]api.ToolCall
			for i := range rounds {
				turns = append(turns,
					[]api.ToolCall{{ID: fmt.Sprintf("refused-%d", i), Name: "command", Args: map[string]any{"command": "touch /x"}}},
					[]api.ToolCall{{ID: fmt.Sprintf("between-%d", i), Name: tc.tool, Args: map[string]any{"command": fmt.Sprintf("between %d", i)}}})
			}
			deps := promptloop.StoreDeps(messages)
			deps.Model.LLM = &scriptedToolSequenceClient{turns: turns}
			deps.Context.Tools, deps.Nudges.DoomLoop = reg, loopguard.NewMemoryDoomLoopGuard()
			deps.Context.Policy = &fixedToolPolicy{metas: []tools.ToolMeta{
				{Name: "command", ArgsSchema: map[string]any{"type": "object"}},
				{Name: "terminal_read", ArgsSchema: map[string]any{"type": "object"}},
			}}
			deps.Context.LoadedTools = func(string) map[string]bool { return map[string]bool{"terminal_read": true} }
			deps.Nudges.FormatDoomLoopReject = func(context.Context, string, string, map[string]any, int, string) (*guidance.Refusal, error) {
				stopped++
				return guidance.NewRefusal(policycode.DoomLoopRepeat, "repeated"), nil
			}
			_, err = promptloop.NewPromptLoopForTest(deps).Run(ctx, promptloop.PromptRunInput{SessionID: sess.ID, Session: sess, History: userHistory("write it"), ProfileID: "coordinator", ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}}})
			testutil.FailErr(t, "run the loop", err)
			if refused+stopped != rounds || (stopped == 0) != tc.renews {
				t.Fatalf("refused=%d stopped=%d of %d, want renewed: %t", refused, stopped, rounds, tc.renews)
			}
		})
	}
}

type retryReadDocuments struct {
	tools.EditorDocuments
	reads map[string]int64
}

func (d retryReadDocuments) FreezeAgentReads(string, string) map[string]int64 {
	return d.reads
}

func TestToolPreflightResolvesOnlyItsFrozenReadPrerequisite(t *testing.T) {
	for _, document := range []string{"required", "other", ""} {
		t.Run(document, func(t *testing.T) {
			ctx := t.Context()
			guard := loopguard.NewMemoryDoomLoopGuard()
			messages := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := messages.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create chat", err)
			args := map[string]any{"path": "a.txt"}
			for response := range loopguard.DoomLoopMaxSameCodeRejects {
				failure := &api.InvocationFailure{Code: "EDITOR_DOCUMENT_READ_REQUIRED", Details: map[string]any{"document_id": "required"}}
				testutil.FailErr(t, "record prerequisite", guard.RecordAttempt(ctx, sess.ID, fmt.Sprint(response), "restore_version", args, failure, false))
			}
			deps := promptloop.StoreDeps(messages)
			deps.Context.Tools, deps.Context.Policy, deps.Nudges.DoomLoop = toolstest.NewRegistry(), &fixedToolPolicy{metas: []tools.ToolMeta{{Name: "restore_version", ArgsSchema: map[string]any{"type": "object"}}}}, guard
			deps.Context.LoadedTools = func(string) map[string]bool { return map[string]bool{"restore_version": true} }
			invoked := 0
			testutil.FailErr(t, "register restore_version", deps.Context.Tools.Register("restore_version", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
				invoked++
				if revision, ok := tctx.Source.EditorReadBases.Basis("required"); !ok || revision != 2 {
					t.Fatal("the restore received no matching frozen read")
				}
				return "Restored.", nil
			}))
			deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".*", FollowUpText: "Finished.", ToolCalls: []llm.MockToolCall{{ID: "retry-restore", Name: "restore_version", Args: args}}}}})
			_, err = promptloop.NewPromptLoopForTest(deps).Run(ctx, promptloop.PromptRunInput{SessionID: sess.ID, Session: sess, History: userHistory("retry the restore after reading"), ProfileID: "implementer", ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID}, Source: tools.InvocationSource{EditorDocuments: retryReadDocuments{reads: map[string]int64{document: 2}}}}})
			testutil.FailErr(t, "run recovered invocation", err)
			want := 0
			if document == "required" {
				want = 1
			}
			if invoked != want {
				t.Fatalf("restore invoked %d times, want %d", invoked, want)
			}
		})
	}
}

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
