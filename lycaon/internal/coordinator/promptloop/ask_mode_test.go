package promptloop

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAskFinalPlanClampsLoadedAndImpliedCalls(t *testing.T) {
	metas := []tools.ToolMeta{
		{Name: "command"}, {Name: "command_output"}, {Name: "request_tools"},
		{Name: "verify"}, {Name: "code_rewrite"}, {Name: "promote_overlay"},
		{Name: "mcp_doc_lookup", Source: tools.ToolSourceMCP, SourceID: "docs", ReadOnlyHint: true},
		{Name: "mcp_doc_update", Source: tools.ToolSourceMCP, SourceID: "docs"},
		{Name: "workflow_advance"}, {Name: "unknown_dynamic"},
	}
	loop := NewPromptLoopForTest(PromptLoopDeps{Context: ContextDeps{
		Policy:             registryTestPolicy{metas: metas},
		ContextSurfaceDeps: ContextSurfaceDeps{MCPAlwaysLoad: func(context.Context, *api.Session) map[string]bool { return map[string]bool{"docs": false} }},
		LoadedTools: func(string) map[string]bool {
			return map[string]bool{
				"verify": true, "code_rewrite": true, "promote_overlay": true,
				"mcp_doc_lookup": true, "mcp_doc_update": true, "unknown_dynamic": true,
			}
		},
		LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
			return toolcontract.ResourcePresence{CommandJobs: true}
		},
	}})
	for _, posture := range api.AllSessionPostureValues() {
		sess := &api.Session{ID: "session", Mode: api.SessionModeAsk, Posture: posture, WorkspacePath: "/project", AgentType: "coordinator"}
		frame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{AdvanceWhenGateMet: "coordinator"}}
		meta, plan := mustCoordinatorToolsForTurn(t, loop, sess, frame)
		for _, name := range []string{"command", "command_output", "mcp_doc_lookup", "request_tools", "workflow_advance"} {
			if !containsMeta(meta, name) {
				t.Errorf("%s: missing %s", posture, name)
			}
		}
		for _, name := range []string{"verify", "code_rewrite", "promote_overlay", "mcp_doc_update", "unknown_dynamic"} {
			if plan.Addressable(name) {
				t.Errorf("%s: prohibited %s is addressable", posture, name)
			}
		}
	}
}

func TestRoundAuthorityKeepsWorkerScopeAcrossUpgradeAndFailsClosed(t *testing.T) {
	root := store.RootAuthority{RootSessionID: "root", Mode: api.SessionModeAsk, Started: true}
	var readErr error
	prompt := &promptContext{Deps: ContextDeps{ResolveEffectiveMode: func(context.Context, string) (store.RootAuthority, error) {
		return root, readErr
	}}}
	worker := &api.Session{ID: "worker", ParentSessionID: "root", Mode: api.SessionModeAsk}
	ask, err := prompt.roundAuthority(t.Context(), worker, true)
	testutil.FailErr(t, "read Ask round", err)
	if tc := ask.toolContext(tools.ToolContext{}); !tc.Source.AskMode || !tc.Source.ReadOnly || tc.Identity.RootSessionID != "root" {
		t.Fatalf("Ask round flags = %+v", tc.Source)
	}
	root.Mode = api.SessionModeAgent
	agent, err := prompt.roundAuthority(t.Context(), worker, true)
	testutil.FailErr(t, "read Agent round", err)
	if tc := agent.toolContext(tools.ToolContext{}); tc.Source.AskMode || !tc.Source.ReadOnly {
		t.Fatalf("Agent worker flags = %+v", tc.Source)
	}
	readErr = errors.New("root unavailable")
	if _, err := prompt.roundAuthority(t.Context(), worker, true); !errors.Is(err, readErr) {
		t.Fatalf("round authority error = %v", err)
	}
	unwired := &promptContext{}
	if _, err := unwired.roundAuthority(t.Context(), worker, true); !errors.Is(err, store.ErrSessionModeUnavailable) {
		t.Fatalf("round ran with no authority resolver: %v", err)
	}
	readErr = nil
	root.Mode = api.SessionMode("corrupt")
	if _, err := prompt.roundAuthority(t.Context(), worker, true); !errors.Is(err, store.ErrSessionModeUnavailable) {
		t.Fatalf("corrupt authority was accepted: %v", err)
	}
}

func TestObserveModeUpgradeCoversMidTurnBetweenTurnAndRestart(t *testing.T) {
	pc := &promptContext{Deps: ContextDeps{ContextSurfaceDeps: ContextSurfaceDeps{SwapObservedSessionMode: observedModes()}}}
	coord := &api.Session{ID: "coord", AgentType: "coordinator"}
	worker := &api.Session{ID: "worker", ParentSessionID: "coord", AgentType: "repo-researcher"}

	if pc.observeModeUpgrade(worker, worker.ID, api.SessionModeAsk, api.SessionModeAgent, nil) {
		t.Fatal("worker child must never emit coordinator mode-upgrade notice")
	}
	if pc.observeModeUpgrade(coord, "direct-agent", api.SessionModeAgent, api.SessionModeAgent, nil) {
		t.Fatal("session starting directly in Agent mode must not emit upgrade notice")
	}
	if pc.observeModeUpgrade(coord, "between-turn", api.SessionModeAsk, api.SessionModeAsk, nil) {
		t.Fatal("Ask round must not emit upgrade notice")
	}
	if !pc.observeModeUpgrade(coord, "between-turn", api.SessionModeAgent, api.SessionModeAgent, nil) {
		t.Fatal("first Agent round after observed Ask turn must emit upgrade notice")
	}
	stamped := []api.Message{{HostSignalID: anchor.SessionAgentEnabled.String()}}
	if pc.observeModeUpgrade(coord, "between-turn", api.SessionModeAgent, api.SessionModeAgent, stamped) {
		t.Fatal("subsequent Agent round must not duplicate upgrade notice")
	}
	if !pc.observeModeUpgrade(coord, "mid-turn", api.SessionModeAsk, api.SessionModeAgent, nil) {
		t.Fatal("mid-turn Ask->Agent switch must emit upgrade notice")
	}

	restarted := &promptContext{}
	priorAskHistory := []api.Message{{
		Role:       api.MessageRoleTool,
		ToolResult: &api.ToolResult{Tool: "command", Outcome: api.ToolResultOutcomeRejected, Codes: []string{policycode.SessionAskModeActive.String()}},
	}}
	if !restarted.observeModeUpgrade(coord, "restarted-session", api.SessionModeAgent, api.SessionModeAgent, priorAskHistory) {
		t.Fatal("restarted process with prior Ask rejection must emit upgrade notice once")
	}
	announced := append(slices.Clone(priorAskHistory), stamped...)
	if (&promptContext{}).observeModeUpgrade(coord, "restarted-announced", api.SessionModeAgent, api.SessionModeAgent, announced) {
		t.Fatal("restarted process must not repeat a notice already given after the Ask rejection")
	}
	reAsked := append(slices.Clone(announced), priorAskHistory...)
	if !(&promptContext{}).observeModeUpgrade(coord, "restarted-reasked", api.SessionModeAgent, api.SessionModeAgent, reAsked) {
		t.Fatal("restarted process must announce an Ask rejection newer than the last notice")
	}
}

// Switching back to Ask and then to Agent again is a new upgrade, even after
// an earlier one was announced in the same history.
func TestObserveModeUpgradeAnnouncesEverySwitch(t *testing.T) {
	pc := &promptContext{Deps: ContextDeps{ContextSurfaceDeps: ContextSurfaceDeps{SwapObservedSessionMode: observedModes()}}}
	coord := &api.Session{ID: "coord", AgentType: "coordinator"}
	stamped := []api.Message{{HostSignalID: anchor.SessionAgentEnabled.String()}}
	if !pc.observeModeUpgrade(coord, "s", api.SessionModeAsk, api.SessionModeAgent, nil) {
		t.Fatal("first Ask->Agent switch must be announced")
	}
	if pc.observeModeUpgrade(coord, "s", api.SessionModeAgent, api.SessionModeAgent, stamped) {
		t.Fatal("the round after an announced switch must not repeat it")
	}
	if pc.observeModeUpgrade(coord, "s", api.SessionModeAsk, api.SessionModeAsk, stamped) {
		t.Fatal("an Ask round is not an upgrade")
	}
	if !pc.observeModeUpgrade(coord, "s", api.SessionModeAgent, api.SessionModeAgent, stamped) {
		t.Fatal("a second Ask->Agent switch must be announced despite the earlier notice")
	}
}

type askModeTestLLMClient struct {
	requests *[][]api.Message
}

func (c *askModeTestLLMClient) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if c.requests != nil {
		*c.requests = append(*c.requests, append([]api.Message(nil), req.Messages...))
	}
	return &modelcall.Completion{Content: "Agent turn completed."}, nil
}

func (c *askModeTestLLMClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	comp, err := c.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: comp.Content, Done: true}
	close(ch)
	return ch, nil
}

func TestBetweenTurnUpgradeNoticeSurvivesSQLReopenAndFailedAppendRetry(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "upgrade-notice.db")

	ctx, upgradedID, ordinaryID := seedAgentUpgradeNoticeSessions(t, ctx, dir, dbPath)

	// 2. Reopen SQL store on the same DB file (simulating host restart between PATCH and the next turn).
	sqlDB2 := testdbfixture.OpenPath(t, dbPath)
	ctx = testdbseed.OwnerCaller(t, ctx, sqlDB2)
	st2 := store.NewSQL(sqlDB2)
	reopenedSess, err := st2.Sessions.Get(ctx, upgradedID)
	testutil.FailErr(t, "get reopened session", err)
	if reopenedSess.Mode != api.SessionModeAgent {
		t.Fatalf("reopened session mode = %s, want agent", reopenedSess.Mode)
	}

	var requests [][]api.Message
	failNoticeAppend := true
	appendErr := errors.New("simulated transient append failure")
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			ResolveEffectiveMode: st2.Sessions.ResolveEffectiveMode,
			Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
				return settings.DefaultSessionLimits(), nil
			},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return append([]api.Message(nil), history...), nil
			},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) { return 1, nil },
		},
		Model: ModelDeps{
			LLM: &askModeTestLLMClient{requests: &requests},
			CompactAfterContextOverflow: func(_ context.Context, _ *api.Session, history []api.Message, _ int) ([]api.Message, error) {
				var out []api.Message
				for _, m := range history {
					if m.HostSignalID != anchor.SessionAgentEnabled.String() {
						out = append(out, m)
					}
				}
				return out, nil
			},
		},
		Closeout: CloseoutDeps{
			CloseoutTrackingDeps: CloseoutTrackingDeps{
				RenderHostKick: func(_ context.Context, _ prompts.Reader, kickID string, _ map[string]any) (string, error) {
					return "[host:" + kickID + "]\nAgent mode is now active.", nil
				},
			},
		},
		Projection: ProjectionDeps{
			AppendMessages: func(ctx context.Context, sessionID string, msgs ...api.Message) error {
				for _, m := range msgs {
					if m.HostSignalID == anchor.SessionAgentEnabled.String() && failNoticeAppend {
						return appendErr
					}
				}
				return st2.Transcript.AppendMessages(ctx, sessionID, msgs...)
			},
		},
	})

	// 3. First attempt after reopen fails when appending session.mode.agent_enabled.
	historyBefore, err := st2.Transcript.GetMessages(ctx, reopenedSess.ID)
	testutil.FailErr(t, "load history before failed attempt", err)
	_, err = loop.Run(ctx, PromptRunInput{
		SessionID:  reopenedSess.ID,
		Session:    reopenedSess,
		History:    historyBefore,
		ProfileID:  "coordinator",
		UserPrompt: "Run in Agent mode",
	})
	if !errors.Is(err, appendErr) {
		t.Fatalf("expected appendErr on failed notice append, got %v", err)
	}
	if len(requests) != 0 {
		t.Fatalf("model requests on failed append = %d, want 0", len(requests))
	}

	// 4. Retry succeeds and delivers session.mode.agent_enabled once in the first eligible request.
	failNoticeAppend = false
	historyRetry, err := st2.Transcript.GetMessages(ctx, reopenedSess.ID)
	testutil.FailErr(t, "load history for retry", err)
	_, err = loop.Run(ctx, PromptRunInput{
		SessionID:  reopenedSess.ID,
		Session:    reopenedSess,
		History:    historyRetry,
		ProfileID:  "coordinator",
		UserPrompt: "Run in Agent mode",
	})
	testutil.FailErr(t, "retry turn after failed append", err)
	if len(requests) != 1 {
		t.Fatalf("model requests after retry = %d, want 1", len(requests))
	}
	if got := countAgentEnabledSignals(requests[0]); got != 1 {
		t.Fatalf("first eligible request after reopen/retry notices = %d, want 1", got)
	}

	// 5. Subsequent turn on the upgraded session does not re-emit the notice.
	historyNext, err := st2.Transcript.GetMessages(ctx, reopenedSess.ID)
	testutil.FailErr(t, "load history for later turn", err)
	if got := countAgentEnabledSignals(historyNext); got != 1 {
		t.Fatalf("persisted transcript notices = %d, want 1", got)
	}
	_, err = loop.Run(ctx, PromptRunInput{
		SessionID:  reopenedSess.ID,
		Session:    reopenedSess,
		History:    historyNext,
		ProfileID:  "coordinator",
		UserPrompt: "Second Agent turn",
	})
	testutil.FailErr(t, "run second Agent turn", err)
	historyAfterSecond, err := st2.Transcript.GetMessages(ctx, reopenedSess.ID)
	testutil.FailErr(t, "load history after second Agent turn", err)
	if got := countAgentEnabledSignals(historyAfterSecond); got != 1 {
		t.Fatalf("persisted transcript notices after second Agent turn = %d, want 1", got)
	}

	// 6. After context compaction removes the delivered signal from the model window,
	// another eligible round (including after another reopen) must not duplicate it.
	turnState := &promptLoopTurnState{history: append([]api.Message(nil), historyAfterSecond...)}
	compactedWindow, err := loop.Model.recoverFromContextOverflow(
		ctx, reopenedSess, reopenedSess.ID, turnState.history, turnState, "", "test-provider", "test-model", 1000,
		&failure.ProviderContextTooSmallError{MaxContext: 100000},
	)
	testutil.FailErr(t, "recover from context overflow", err)
	if got := countAgentEnabledSignals(compactedWindow); got != 0 || countAgentEnabledSignals(turnState.history) != 0 {
		t.Fatalf("compacted window still contains notice: %d", got)
	}
	authAfterDeliver, err := st2.Sessions.ResolveEffectiveMode(ctx, reopenedSess.ID)
	testutil.FailErr(t, "resolve authority after notice delivery", err)
	if !authAfterDeliver.UpgradedFromAsk || !authAfterDeliver.AgentNoticeDelivered {
		t.Fatalf("authority after notice delivery = %+v, want UpgradedFromAsk=true AgentNoticeDelivered=true", authAfterDeliver)
	}
	beforeCompactedReqs := len(requests)
	_, err = loop.Run(ctx, PromptRunInput{
		SessionID:  reopenedSess.ID,
		Session:    reopenedSess,
		History:    compactedWindow,
		ProfileID:  "coordinator",
		UserPrompt: "Third Agent turn with compacted window",
	})
	testutil.FailErr(t, "run third Agent turn with compacted window", err)
	if len(requests) != beforeCompactedReqs+1 {
		t.Fatalf("model requests after compacted turn = %d, want %d", len(requests), beforeCompactedReqs+1)
	}
	if got := countAgentEnabledSignals(requests[len(requests)-1]); got != 0 {
		t.Fatalf("compacted-window request re-emitted notice %d times, want 0", got)
	}
	historyAfterCompacted, err := st2.Transcript.GetMessages(ctx, reopenedSess.ID)
	testutil.FailErr(t, "load history after compacted turn", err)
	if got := countAgentEnabledSignals(historyAfterCompacted); got != 1 {
		t.Fatalf("persisted transcript notices after compacted turn = %d, want 1", got)
	}

	// 7. Ordinary Agent session never receives session.mode.agent_enabled.
	reopenedOrdinary, err := st2.Sessions.Get(ctx, ordinaryID)
	testutil.FailErr(t, "get reopened ordinary session", err)
	_, err = loop.Run(ctx, PromptRunInput{
		SessionID:  reopenedOrdinary.ID,
		Session:    reopenedOrdinary,
		History:    nil,
		ProfileID:  "coordinator",
		UserPrompt: "Ordinary Agent turn",
	})
	testutil.FailErr(t, "run ordinary Agent turn", err)
	ordinaryMsgs, err := st2.Transcript.GetMessages(ctx, reopenedOrdinary.ID)
	testutil.FailErr(t, "load ordinary session messages", err)
	if got := countAgentEnabledSignals(ordinaryMsgs); got != 0 {
		t.Fatalf("ordinary Agent session notices = %d, want 0", got)
	}
}

func countAgentEnabledSignals(msgs []api.Message) int {
	n := 0
	for _, m := range msgs {
		if m.HostSignalID == anchor.SessionAgentEnabled.String() {
			n++
		}
	}
	return n
}

func seedAgentUpgradeNoticeSessions(t *testing.T, ctx context.Context, dir, dbPath string) (context.Context, string, string) {
	t.Helper()
	// 1. Create and start an Ask session, then upgrade it to Agent between turns and close the DB.
	sqlDB1 := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, sqlDB1, testdbseed.DefaultProjectID, dir)
	ctx = testdbseed.OwnerCaller(t, ctx, sqlDB1)
	st1 := store.NewSQL(sqlDB1)
	ask := api.SessionModeAsk
	sess, err := st1.Sessions.Create(ctx, api.CreateSessionRequest{Mode: &ask, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create Ask session", err)
	_, err = st1.Turns.BeginTurn(ctx, store.TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st1.DB(), sess.ID, string(store.TurnOriginUser))}})
	testutil.FailErr(t, "latch Ask turn start", err)
	testutil.FailErr(t, "append turn 1 messages", st1.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "inspect in Ask"},
		api.Message{ID: "a1", Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel, Content: "Ask reply"},
	))
	_, err = st1.Sessions.SetMode(ctx, sess.ID, api.SessionModeAgent)
	testutil.FailErr(t, "upgrade Ask -> Agent between turns", err)

	// Also create an ordinary Agent session (switched from Ask before starting) to verify it never gets a notice.
	ordinary, err := st1.Sessions.Create(ctx, api.CreateSessionRequest{Mode: &ask, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create unstarted Ask session", err)
	_, err = st1.Sessions.SetMode(ctx, ordinary.ID, api.SessionModeAgent)
	testutil.FailErr(t, "switch unstarted session to Agent", err)
	_, err = st1.Turns.BeginTurn(ctx, store.TurnStart{SessionID: ordinary.ID, ProjectID: ordinary.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st1.DB(), ordinary.ID, string(store.TurnOriginUser))}})
	testutil.FailErr(t, "start ordinary Agent turn", err)

	testutil.FailErr(t, "close store before next turn", sqlDB1.Close())
	return ctx, sess.ID, ordinary.ID
}

func TestAgentEnabledNudgeSeparatesHeldCallsFromRunningCommands(t *testing.T) {
	cases := []struct {
		name            string
		presence        toolcontract.ResourcePresence
		wantRunningJobs bool
		wantHeldCalls   bool
	}{
		{
			name:            "held_calls_only",
			presence:        toolcontract.ResourcePresence{HeldCalls: true},
			wantRunningJobs: false,
			wantHeldCalls:   true,
		},
		{
			name:            "running_commands_only",
			presence:        toolcontract.ResourcePresence{CommandJobs: true},
			wantRunningJobs: true,
			wantHeldCalls:   false,
		},
		{
			name:            "both",
			presence:        toolcontract.ResourcePresence{CommandJobs: true, HeldCalls: true},
			wantRunningJobs: true,
			wantHeldCalls:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotVars map[string]any
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context: ContextDeps{
					LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
						return tc.presence
					},
				},
				Closeout: CloseoutDeps{
					RenderHostKick: func(_ context.Context, _ prompts.Reader, _ string, vars map[string]any) (string, error) {
						gotVars = vars
						return "rendered", nil
					},
				},
			})
			state := &promptLoopTurnState{}
			sess := &api.Session{ID: "sess-1", Mode: api.SessionModeAgent, AgentType: "coordinator"}
			_, err := loop.appendAgentEnabledNudge(t.Context(), sess, sess.ID, "implement", state)
			testutil.FailErr(t, "appendAgentEnabledNudge", err)

			if got, _ := gotVars["has_running_jobs"].(bool); got != tc.wantRunningJobs {
				t.Fatalf("has_running_jobs = %v, want %v (vars=%+v)", got, tc.wantRunningJobs, gotVars)
			}
			gotHeld, hasKey := gotVars["has_held_calls"].(bool)
			if !hasKey || gotHeld != tc.wantHeldCalls {
				t.Fatalf("has_held_calls = (%v, present=%v), want %v (vars=%+v)", gotHeld, hasKey, tc.wantHeldCalls, gotVars)
			}
		})
	}
}
