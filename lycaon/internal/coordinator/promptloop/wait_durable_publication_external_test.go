package promptloop_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// parkingArgs are the arguments of a command that waits for a worker.
var parkingArgs = map[string]any{"command": `wait "$db/records.db" "SELECT id FROM tasks WHERE kind = 'worker' AND state = 'done'"`}

// TestLoopReloadRetainsPublishedMidTurnNoteForWaitGuard verifies BR08/I9 at the
// loop level: a note published on iteration n survives the between-iteration
// history reload and is visible to BeforeToolRun on iteration n+1, so wait is
// not refused with WAIT_HIDDEN_TEXT.
func TestLoopReloadRetainsPublishedMidTurnNoteForWaitGuard(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	userMsg := api.Message{
		ID:        "u-1",
		Role:      api.MessageRoleUser,
		Origin:    api.MessageOriginUser,
		Content:   "build it",
		CreatedAt: time.Now().UTC(),
	}
	testutil.FailErr(t, "append user message", st.Transcript.AppendMessages(ctx, sess.ID, userMsg))

	reg := tools.NewDefaultRegistry()
	dispatched := 0
	testutil.FailErr(t, "register task", reg.Register("task", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		dispatched++
		tctx.Effects.Out.Dispatch = &api.WorkerDispatch{WorkerID: "job-1"}
		return `{"job_id":"job-1","status":"enqueued"}`, nil
	}))
	waitRuns := 0
	testutil.FailErr(t, "register command", reg.Register("command", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		waitRuns++
		tctx.Effects.Out.Completion = &api.ToolCompletion{Operation: "wait", State: "parked", ResourceKind: "wait"}
		return `{"status":"sleeping"}`, nil
	}))

	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{
			Content:   "Dispatching a worker to build the app.",
			ToolCalls: []api.ToolCall{{ID: "tc-task", Name: "task", Args: taskCallArgs("implementer", "build the app")}},
		},
		{
			ToolCalls: []api.ToolCall{{ID: "tc-wait", Name: "command", Args: parkingArgs}},
		},
		{
			Content: "Done.",
		},
	}}

	var (
		waitBeforeToolCalled bool
		waitHistory          []api.Message
		waitVisibility       guard.WaitVisibility
		waitRefusedByOAR     bool
		reloadedHistories    int
	)

	deps := promptloop.StoreDeps(st)
	deps.Context.LoadedTools = func(string) map[string]bool {
		return map[string]bool{"task": true, "command": true}
	}
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.ImplementSessionState = func(context.Context, *api.Session) surface.ImplementSessionState {
		return surface.ImplementSessionState{WorkersInFlight: dispatched}
	}
	deps.Tools.ReloadHistory = func(ctx context.Context, sessionID string, sess *api.Session) ([]api.Message, error) {
		reloadedHistories++
		stored, err := st.Transcript.GetMessages(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		assembled, _ := promptassembly.Assemble(sess, stored, promptassembly.Config{
			CompactionConfig: compaction.DefaultCompactionConfig(),
		})
		return assembled, nil
	}
	deps.Tools.BeforeToolRun = func(_ context.Context, sess *api.Session, history []api.Message, tool string, args map[string]any) (string, bool, error) {
		if tool != "command" {
			return "", false, nil
		}
		waitBeforeToolCalled = true
		waitHistory = append([]api.Message(nil), history...)
		waitVisibility = guard.DeriveWaitVisibility(t.Context(), history)
		gc := oar.NewGuardContext()
		guard.ObserveWaitVisibility(t.Context(), sess, history, tool, args, true, gc)
		if oartest.EvaluateHasCode(t, gc, oar.AnchorCoordinatorPreInvoke, policycode.WaitHiddenText.String()) {
			waitRefusedByOAR = true
			return "", false, guidance.NewRefusal(policycode.WaitHiddenText, "unpublished draft")
		}
		return "", false, nil
	}

	loop := promptloop.NewPromptLoopForTest(deps)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   []api.Message{userMsg},
		ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"},
		},
	})
	testutil.FailErr(t, "loop.Run", err)

	stored, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get stored messages", err)

	var carrierID, noteID string
	for _, msg := range stored {
		if msg.Role == api.MessageRoleAssistant && len(msg.ToolCalls) > 0 && msg.ToolCalls[0].Name == "task" {
			carrierID = msg.ID
		}
		if api.IsAgentNoteMessage(msg) {
			noteID = msg.ID
		}
	}
	if carrierID == "" || noteID == "" || noteID != api.MidTurnNoteID(carrierID) {
		t.Fatalf("expected published derived note in store: carrierID=%q noteID=%q want=%q", carrierID, noteID, api.MidTurnNoteID(carrierID))
	}
	if reloadedHistories == 0 {
		t.Fatal("expected ReloadHistory to run between iterations")
	}
	if !waitBeforeToolCalled {
		for i, m := range stored {
			t.Logf("stored[%d] id=%s role=%s kind=%s content=%q toolCalls=%d toolResult=%+v", i, m.ID, m.Role, m.Kind, m.Content, len(m.ToolCalls), m.ToolResult)
		}
		t.Fatal("expected BeforeToolRun to be called for wait on iteration n+1")
	}

	hasNoteInBeforeToolRun := false
	for _, msg := range waitHistory {
		if msg.ID == noteID && api.IsAgentNoteMessage(msg) {
			hasNoteInBeforeToolRun = true
			break
		}
	}
	storedVis := guard.DeriveWaitVisibility(t.Context(), stored)
	t.Logf("stored_note=%s reloaded=%d before_tool_has_note=%v wait_visibility=%+v stored_visibility=%+v refused=%v wait_runs=%d",
		noteID, reloadedHistories, hasNoteInBeforeToolRun, waitVisibility, storedVis, waitRefusedByOAR, waitRuns)

	if !hasNoteInBeforeToolRun {
		t.Fatalf("history handed to BeforeToolRun on iteration n+1 lacks published note %s (reloaded=%d, waitVisibility=%+v, refused=%v)",
			noteID, reloadedHistories, waitVisibility, waitRefusedByOAR)
	}
	if waitVisibility.Pending() {
		t.Fatalf("DeriveWaitVisibility on BeforeToolRun history reported Pending=true: %+v", waitVisibility)
	}
	if waitRefusedByOAR || waitRuns != 1 {
		t.Fatalf("wait was refused=%v waitRuns=%d, want refused=false waitRuns=1", waitRefusedByOAR, waitRuns)
	}
}

// TestLoopReloadRefusesWaitAfterWithheldUpdate confirms that a wait after an
// update that was withheld (never published as a note) is still refused with
// WAIT_HIDDEN_TEXT after history reload.
func TestLoopReloadRefusesWaitAfterWithheldUpdate(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	userMsg := api.Message{
		ID:        "u-withheld",
		Role:      api.MessageRoleUser,
		Origin:    api.MessageOriginUser,
		Content:   "build it",
		CreatedAt: time.Now().UTC(),
	}
	testutil.FailErr(t, "append user message", st.Transcript.AppendMessages(ctx, sess.ID, userMsg))

	reg := tools.NewDefaultRegistry()
	dispatched := 0
	testutil.FailErr(t, "register task", reg.Register("task", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		dispatched++
		tctx.Effects.Out.Dispatch = &api.WorkerDispatch{WorkerID: "job-1"}
		return `{"job_id":"job-1","status":"enqueued"}`, nil
	}))
	waitRuns := 0
	testutil.FailErr(t, "register command", reg.Register("command", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		waitRuns++
		tctx.Effects.Out.Completion = &api.ToolCompletion{Operation: "wait", State: "parked", ResourceKind: "wait"}
		return `{"status":"sleeping"}`, nil
	}))

	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{
			// Invalid citation forces mid-turn publication to withhold this update.
			Content:   "Found the issue in [read#999], dispatching worker.",
			ToolCalls: []api.ToolCall{{ID: "tc-task", Name: "task", Args: taskCallArgs("implementer", "fix it")}},
		},
		{
			ToolCalls: []api.ToolCall{{ID: "tc-wait", Name: "command", Args: parkingArgs}},
		},
		{
			Content: "Done.",
		},
	}}

	var (
		waitBeforeToolCalled bool
		waitRefusedByOAR     bool
	)

	deps := promptloop.StoreDeps(st)
	deps.Context.LoadedTools = func(string) map[string]bool {
		return map[string]bool{"task": true, "command": true}
	}
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.ImplementSessionState = func(context.Context, *api.Session) surface.ImplementSessionState {
		return surface.ImplementSessionState{WorkersInFlight: dispatched}
	}
	deps.Tools.ReloadHistory = func(ctx context.Context, sessionID string, sess *api.Session) ([]api.Message, error) {
		stored, err := st.Transcript.GetMessages(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		assembled, _ := promptassembly.Assemble(sess, stored, promptassembly.Config{
			CompactionConfig: compaction.DefaultCompactionConfig(),
		})
		return assembled, nil
	}
	deps.Tools.BeforeToolRun = func(_ context.Context, sess *api.Session, history []api.Message, tool string, args map[string]any) (string, bool, error) {
		if tool != "command" {
			return "", false, nil
		}
		waitBeforeToolCalled = true
		gc := oar.NewGuardContext()
		guard.ObserveWaitVisibility(t.Context(), sess, history, tool, args, true, gc)
		if oartest.EvaluateHasCode(t, gc, oar.AnchorCoordinatorPreInvoke, policycode.WaitHiddenText.String()) {
			waitRefusedByOAR = true
			return "", false, guidance.NewRefusal(policycode.WaitHiddenText, "unpublished draft")
		}
		return "", false, nil
	}

	loop := promptloop.NewPromptLoopForTest(deps)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   []api.Message{userMsg},
		ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"},
		},
	})
	testutil.FailErr(t, "loop.Run", err)

	stored, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get stored messages", err)
	for _, msg := range stored {
		if api.IsAgentNoteMessage(msg) {
			t.Fatalf("withheld update must not publish a note: %+v", msg)
		}
	}
	if !waitBeforeToolCalled {
		t.Fatal("expected BeforeToolRun to be called for wait")
	}
	if !waitRefusedByOAR || waitRuns != 0 {
		t.Fatalf("wait after withheld update: refused=%v waitRuns=%d, want refused=true waitRuns=0", waitRefusedByOAR, waitRuns)
	}
}

type watchPromptHarness struct {
	store           *store.Repositories
	session         *api.Session
	watches         *watch.Store
	clock           *testutil.FakeClock
	ceSvc           *closeoutevidence.Service
	deps            promptloop.PromptLoopDeps
	pendingWatch    inject.WatchDelivery
	deliveredBlocks []string
	noteWithheld    []string
}

func newWatchPromptHarness(t *testing.T, completions ...*modelcall.Completion) *watchPromptHarness {
	t.Helper()
	repos := storetest.New(t, "project")
	repos.SetDataDir(t.TempDir())
	sess, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "project")
	testutil.FailErr(t, "create session", err)

	clock := testutil.NewFakeClock(time.Date(2026, 12, 6, 17, 19, 0, 0, time.UTC))
	ws := watch.NewStore(repos.DB(), clock, watch.ProjectRootAuthority(repos.DB()))
	ws.SetMatchReceiptMint(repos.Evidence.MintWatchMatchReceiptTx)

	ceSvc := closeoutevidence.New(repos.Sessions, repos.Evidence)
	ceSvc.SetWatchMatches(ws)

	delivery := &watch.Delivery{Store: ws}
	h := &watchPromptHarness{
		store:   repos,
		session: sess,
		watches: ws,
		clock:   clock,
		ceSvc:   ceSvc,
	}

	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register recall", reg.Register("recall", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return `{"ok":true}`, nil
	}))

	reqSeq := 0
	deps := promptloop.StoreDeps(repos)
	deps.Model.LLM = &sequentialLLMClient{completions: completions}
	deps.Context.Tools = reg
	deps.Context.Policy = &recordingToolPolicy{}
	deps.Context.BuildMessages = func(ctx context.Context, s *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
		reqSeq++
		d, err := delivery.PrepareWatches(ctx, s, inject.WatchDestination{Key: fmt.Sprintf("req-%d", reqSeq)})
		if err != nil {
			return nil, err
		}
		h.pendingWatch = d
		out := append([]api.Message(nil), history...)
		if d.Block != "" {
			h.deliveredBlocks = append(h.deliveredBlocks, d.Block)
			out = append(out, api.Message{Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: d.Block})
		}
		return out, nil
	}
	deps.Context.CommitTurnContext = func(ctx context.Context, sessionID, _ string, _ []api.Message) error {
		if h.pendingWatch.DeliveryID == "" {
			return nil
		}
		err := delivery.CommitWatches(ctx, sessionID, h.pendingWatch)
		h.pendingWatch = inject.WatchDelivery{}
		return err
	}

	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hints", err)
	deps.Closeout.HintConfig = hints
	deps.Closeout.RejectFmt = guidance.NewStaticRejectFormatter(hints)
	deps.Closeout.EvidenceLedger = ceSvc
	deps.Closeout.CitationRoots = func(context.Context, *api.Session) evidence.CitationRoots { return evidence.CitationRoots{} }
	deps.Closeout.EvaluateMidTurnNote = func(_ context.Context, _ *api.Session, gc *oar.GuardContext) error {
		h.noteWithheld = append(h.noteWithheld, gc.Rejection.RejectObservation)
		return nil
	}
	h.deps = deps
	return h
}

func (h *watchPromptHarness) run(t *testing.T, history []api.Message) (*promptloop.PromptRunResult, []api.Message) {
	t.Helper()
	ctx := t.Context()
	exec, err := h.store.Turns.BeginTurn(ctx, store.TurnStart{
		SessionID: h.session.ID, ProjectID: h.session.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
		SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, h.store.DB(), h.session.ID, string(store.TurnOriginUser))},
	})
	testutil.FailErr(t, "begin turn", err)
	res, err := promptloop.NewPromptLoopForTest(h.deps).Run(ctx, promptloop.PromptRunInput{
		SessionID: h.session.ID, Session: h.session, TurnID: exec.Turn.ID, AttemptID: exec.Attempt.ID,
		History: history, ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.session.ID, ProjectID: h.session.ProjectID}},
	})
	testutil.FailErr(t, "run prompt loop", err)
	msgs, err := h.store.Transcript.GetMessages(ctx, h.session.ID)
	testutil.FailErr(t, "read transcript", err)
	return res, msgs
}

// TestPromptLoopSameRequestWatchBlockCloseoutAndNote covers the observed case end to end:
// a request carries "- [watch_match#1] ...", CommitTurnContext commits the delivery before
// auditing, and both a closeout and a mid-turn note beside a tool call citing [watch_match#1]
// are stored as traced with watch_match#1 in cited_evidence.
func TestPromptLoopSameRequestWatchBlockCloseoutAndNote(t *testing.T) {
	t.Run("closeout", func(t *testing.T) {
		h := newWatchPromptHarness(t, &modelcall.Completion{
			Content: "The old server has stopped [watch_match#1].",
		})
		intentAt := h.clock.Now()
		h.clock.Advance(2 * time.Second)

		owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: h.session.ProjectID, SessionID: h.session.ID}
		reg, err := h.watches.Register(t.Context(), watch.RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"srv-1"}}},
		})
		testutil.FailErr(t, "register watch", err)
		_, _, err = h.watches.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
			SourceKind:   "process_done",
			OccurrenceID: "process_done:srv-1",
			Outcome:      "failed",
			Evidence:     map[string]any{"exit_code": 130, "termination": "stopped_by_agent"},
		}, nil)
		testutil.FailErr(t, "record watch match", err)

		res, msgs := h.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Restart the server.", CreatedAt: intentAt}})
		if len(h.deliveredBlocks) != 1 {
			t.Fatalf("delivered watch blocks = %d, want 1", len(h.deliveredBlocks))
		}
		var closeout api.Message
		for _, m := range msgs {
			if m.ID == res.LastAssistantID {
				closeout = m
			}
		}
		if closeout.Content != "The old server has stopped." {
			t.Fatalf("closeout content = %q, want %q", closeout.Content, "The old server has stopped.")
		}
		if closeout.Grounding == nil || !closeout.Grounding.Traced || closeout.Grounding.EvidenceOptional {
			t.Fatalf("closeout grounding = %+v, want Traced=true EvidenceOptional=false", closeout.Grounding)
		}
		if len(closeout.Grounding.CitedEvidence) != 1 || closeout.Grounding.CitedEvidence[0].Handle != "watch_match#1" {
			t.Fatalf("closeout cited_evidence = %+v, want [watch_match#1]", closeout.Grounding.CitedEvidence)
		}
	})

	t.Run("mid_turn_note_beside_tool_call", func(t *testing.T) {
		h := newWatchPromptHarness(t,
			&modelcall.Completion{
				Content:   "The old server has stopped [watch_match#1].",
				ToolCalls: []api.ToolCall{{ID: "tc-1", Name: "recall", Args: map[string]any{"query": "handle:watch_match#1"}}},
			},
			&modelcall.Completion{
				Content: "Confirmed the old server stopped [watch_match#1].",
			},
		)
		intentAt := h.clock.Now()
		h.clock.Advance(2 * time.Second)

		owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: h.session.ProjectID, SessionID: h.session.ID}
		reg, err := h.watches.Register(t.Context(), watch.RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"srv-1"}}},
		})
		testutil.FailErr(t, "register watch", err)
		_, _, err = h.watches.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
			SourceKind:   "process_done",
			OccurrenceID: "process_done:srv-1",
			Outcome:      "failed",
			Evidence:     map[string]any{"exit_code": 130, "termination": "stopped_by_agent"},
		}, nil)
		testutil.FailErr(t, "record watch match", err)

		_, msgs := h.run(t, []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "Restart the server.", CreatedAt: intentAt}})
		if len(h.deliveredBlocks) != 1 {
			t.Fatalf("delivered watch blocks = %d, want 1", len(h.deliveredBlocks))
		}
		var note api.Message
		foundNote := false
		for _, m := range msgs {
			if api.IsAgentNoteMessage(m) {
				note = m
				foundNote = true
			}
		}
		if !foundNote {
			t.Fatalf("expected published agent_note row, withheld=%v", h.noteWithheld)
		}
		if note.Grounding == nil || !note.Grounding.Traced || note.Grounding.EvidenceOptional {
			t.Fatalf("note grounding = %+v, want Traced=true EvidenceOptional=false", note.Grounding)
		}
		if len(note.Grounding.CitedEvidence) != 1 || note.Grounding.CitedEvidence[0].Handle != "watch_match#1" {
			t.Fatalf("note cited_evidence = %+v, want [watch_match#1]", note.Grounding.CitedEvidence)
		}
	})
}

// TestPromptLoopWakeTurnFirstTextMidTurnNoteRequiresCitation proves that notes
// and closeouts share one citation-requirement rule: on a wake turn whose first
// text is a mid-turn note (no tool calls yet), an uncited note is withheld while
// a note citing [watch_match#1] is published as traced. The notice reaches the next
// request also when the user's message arrives while the tools run.
func TestPromptLoopWakeTurnFirstTextMidTurnNoteRequiresCitation(t *testing.T) {
	setupWakeTurn := func(t *testing.T, completions ...*modelcall.Completion) (*watchPromptHarness, []api.Message) {
		t.Helper()
		h := newWatchPromptHarness(t, completions...)
		wakeOpenedAt := h.clock.Now()
		h.clock.Advance(time.Second)

		owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: h.session.ProjectID, SessionID: h.session.ID}
		reg, err := h.watches.Register(t.Context(), watch.RegisterRequest{
			Owner:      owner,
			Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"srv-wake"}}},
			Delivery:   watch.DeliveryWake,
		})
		testutil.FailErr(t, "register wake watch", err)
		_, _, err = h.watches.RecordMatch(t.Context(), reg.WatchID, watch.MatchInput{
			SourceKind:   "process_done",
			OccurrenceID: "process_done:srv-wake",
			Outcome:      "failed",
			Evidence:     map[string]any{"exit_code": 1},
		}, nil)
		testutil.FailErr(t, "record wake match", err)

		var wakeText string
		ok, err := watch.TryScheduleAmbientWake(t.Context(), h.watches, h.session.ID, watch.AmbientWakeGate{
			DispatchTurn: func(ctx context.Context, _, _, text string, admission *store.SubmissionAdmission) error {
				if !admission.Eligible(ctx) {
					t.Fatal("wake refused")
				}
				tx, err := h.store.DB().BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if err := admission.BeforeCommit(ctx, tx); err != nil {
					return err
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				wakeText = text
				return admission.AfterCommit()
			},
		})
		testutil.FailErr(t, "schedule wake", err)
		if !ok {
			t.Fatal("expected ambient wake to admit")
		}
		history := []api.Message{{
			ID: "wake-1", Role: api.MessageRoleUser, Origin: api.MessageOriginHost,
			Kind: api.MessageKindHostLoopWake, Content: wakeText, CreatedAt: wakeOpenedAt,
		}}
		return h, history
	}

	t.Run("uncited_note_withheld", func(t *testing.T) {
		h, history := setupWakeTurn(t,
			&modelcall.Completion{
				Content:   "Checking why the server stopped.",
				ToolCalls: []api.ToolCall{{ID: "tc-1", Name: "recall", Args: map[string]any{"query": "handle:watch_match#1"}}},
			},
			&modelcall.Completion{
				Content: "The server stopped [watch_match#1].",
			},
		)
		delivered := 0
		h.deps.Inbox.TakePolicyFeedback = func(context.Context, string) ([]api.Message, error) {
			var rows []api.Message
			for ; delivered < len(h.noteWithheld); delivered++ {
				rows = append(rows, api.Message{ID: "notice", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, Content: h.noteWithheld[delivered]})
			}
			return rows, nil
		}
		sent := false
		h.deps.Inbox.TakeUserSend = func(context.Context, string) ([]api.Message, error) {
			if len(h.noteWithheld) == 0 || sent {
				return nil, nil
			}
			sent = true
			return []api.Message{{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Any news?", CreatedAt: h.clock.Now()}}, nil
		}
		var requests []string
		build := h.deps.Context.BuildMessages
		h.deps.Context.BuildMessages = func(ctx context.Context, s *api.Session, history []api.Message, frame *inject.CoordinatorTurnFrame) ([]api.Message, error) {
			var ids []string
			for _, msg := range history {
				if msg.ID == "u2" || msg.ID == "notice" {
					ids = append(ids, msg.ID)
				}
			}
			requests = append(requests, strings.Join(ids, " "))
			return build(ctx, s, history, frame)
		}
		_, msgs := h.run(t, history)
		if slices.ContainsFunc(msgs, api.IsAgentNoteMessage) {
			t.Fatal("expected the uncited wake-turn note to be withheld")
		}
		if !slices.Equal(h.noteWithheld, []string{"mid_turn_note_ungrounded"}) {
			t.Fatalf("withheld codes = %v, want [mid_turn_note_ungrounded]", h.noteWithheld)
		}
		if len(requests) < 2 || requests[0] != "" || requests[1] != "u2 notice" {
			t.Fatalf("rows per request = %q, want the message and one notice in the second", requests)
		}
	})

	t.Run("cited_note_published", func(t *testing.T) {
		h, history := setupWakeTurn(t,
			&modelcall.Completion{
				Content:   "The server stopped [watch_match#1].",
				ToolCalls: []api.ToolCall{{ID: "tc-1", Name: "recall", Args: map[string]any{"query": "handle:watch_match#1"}}},
			},
			&modelcall.Completion{
				Content: "Confirmed server stop [watch_match#1].",
			},
		)
		_, msgs := h.run(t, history)
		var note api.Message
		found := false
		for _, m := range msgs {
			if api.IsAgentNoteMessage(m) {
				note = m
				found = true
			}
		}
		if !found {
			t.Fatalf("expected cited wake-turn note to publish, withheld=%v", h.noteWithheld)
		}
		if note.Grounding == nil || !note.Grounding.Traced || len(note.Grounding.CitedEvidence) != 1 || note.Grounding.CitedEvidence[0].Handle != "watch_match#1" {
			t.Fatalf("note grounding = %+v, want traced with watch_match#1", note.Grounding)
		}
	})
}
