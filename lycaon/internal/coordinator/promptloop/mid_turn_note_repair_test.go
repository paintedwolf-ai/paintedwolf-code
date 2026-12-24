package promptloop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

type repairNotice struct {
	observation string
	data        map[string]any
}

type midTurnRepairHarness struct {
	loop        *PromptLoop
	repos       *store.Repositories
	ledger      *midTurnLedgerStub
	sess        *api.Session
	notices     []repairNotice
	mutations   int
	waitLeases  int
	retracted   []string
	mintOnWrite bool
}

func newMidTurnRepairHarness(t *testing.T) *midTurnRepairHarness {
	t.Helper()
	ctx := context.Background()
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	mode := api.SessionModeAgent
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
		Mode:    &mode,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	sess.Mode = api.SessionModeAgent

	h := &midTurnRepairHarness{
		repos:  repos,
		ledger: &midTurnLedgerStub{},
		sess:   sess,
	}
	h.ledger.records = []evidence.Record{
		{
			Handle:     "read#1",
			Kind:       "read",
			Shape:      evidence.ShapeFileRegion,
			SourceTool: "read",
			Path:       "app.go",
			LineRanges: []evidence.LineRange{{Start: 1, End: 20}},
			Body:       []string{"package app"},
		},
	}

	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register task", reg.Register("task", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		h.mutations++
		if h.mintOnWrite {
			h.ledger.records = append(h.ledger.records, evidence.Record{
				Handle:     "task#2",
				Kind:       "task",
				Shape:      evidence.ShapeCommand,
				SourceTool: "task",
				Body:       []string{"mutated"},
			})
		}
		return `{"job_id":"job-1","status":"enqueued"}`, nil
	}))
	testutil.FailErr(t, "register wait", reg.Register("wait", func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		h.waitLeases++
		tc.Effects.Out.Completion = &api.ToolCompletion{Operation: "wait", State: "parked", ResourceKind: "wait"}
		return `{"status":"sleeping"}`, nil
	}))

	h.loop = NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{Tools: reg},
		Projection: ProjectionDeps{
			AppendMessages: func(ctx context.Context, sessionID string, msgs ...api.Message) error {
				return repos.Transcript.AppendMessages(ctx, sessionID, msgs...)
			},
			UpdateMessage: func(ctx context.Context, sessionID, messageID string, msg api.Message) error {
				if msg.DraftStatus == api.DraftStatusRejected {
					h.retracted = append(h.retracted, messageID)
				}
				_, err := storetest.ReplaceMessage(ctx, repos.Transcript, sessionID, messageID, msg)
				if err != nil {
					// Synthetic in-memory turns may not be persisted before retraction.
					return nil
				}
				return nil
			},
			AppendDraftVersion: func(ctx context.Context, sessionID, slotID, body, outcomeCode string) (int, error) {
				return repos.Transcript.AppendDraftVersion(ctx, sessionID, slotID, body, outcomeCode)
			},
		},
		Tools: ToolsDeps{
			BeforeToolRun: func(_ context.Context, sess *api.Session, history []api.Message, tool string, _ map[string]any) (string, bool, error) {
				if tool != "wait" {
					return "", false, nil
				}
				gc := oar.NewGuardContext()
				guard.ObserveWaitVisibility(sess, history, tool, true, gc)
				if oartest.EvaluateHasCode(t, gc, oar.AnchorCoordinatorPreInvoke, policycode.WaitHiddenText.String()) {
					return "", false, guidance.NewRefusal(policycode.WaitHiddenText, "")
				}
				return "", false, nil
			},
		},
		Closeout: CloseoutDeps{
			EvidenceLedger:     h.ledger,
			MidTurnNoteRepairs: repos.MidTurnNoteRepairs,
			EvaluateMidTurnNote: func(_ context.Context, _ *api.Session, gc *oar.GuardContext) error {
				code := strings.ToUpper(gc.Rejection.RejectObservation)
				var copied map[string]any
				if gc.RejectData != nil {
					if raw, ok := gc.RejectData[code]; ok {
						copied = make(map[string]any, len(raw))
						for k, v := range raw {
							copied[k] = v
						}
					}
				}
				h.notices = append(h.notices, repairNotice{
					observation: gc.Rejection.RejectObservation,
					data:        copied,
				})
				return nil
			},
		},
	})
	return h
}

func (h *midTurnRepairHarness) baseHistory(intentID string) []api.Message {
	return []api.Message{
		{ID: intentID, Role: api.MessageRoleUser, Content: "Update app.go"},
		{ID: "tool-read-1", Role: api.MessageRoleTool, Content: "read#1", EvidenceHandles: []string{"read#1"}},
	}
}

func (h *midTurnRepairHarness) newTurnState(intentID string) *promptLoopTurnState {
	return &promptLoopTurnState{
		history: h.baseHistory(intentID),
		turnBatchState: turnBatchState{
			turnToolPlan: toolsurface.Compile([]string{"task", "wait"}, nil),
		},
	}
}

func (h *midTurnRepairHarness) captureBoundary(t *testing.T) string {
	t.Helper()
	raw, err := guidance.CaptureMidTurnEvidenceBoundary(guidance.CloseoutEvidence{
		Ledger: evidence.AssembleLedger(h.ledger.records),
	}, nil)
	testutil.FailErr(t, "capture boundary", err)
	return raw
}

func (h *midTurnRepairHarness) lastToken(t *testing.T) string {
	t.Helper()
	if len(h.notices) == 0 {
		t.Fatal("expected at least one mid-turn notice")
	}
	last := h.notices[len(h.notices)-1]
	tok, _ := last.data["mid_turn_repair_token"].(string)
	if tok == "" {
		t.Fatalf("expected non-empty mid_turn_repair_token in notice %+v", last)
	}
	return tok
}

func countAgentNotes(t *testing.T, repos *store.Repositories, sessionID string) []api.Message {
	t.Helper()
	msgs, err := repos.Transcript.GetMessages(context.Background(), sessionID)
	testutil.FailErr(t, "get transcript messages", err)
	var out []api.Message
	for _, m := range msgs {
		if api.IsAgentNoteMessage(m) {
			out = append(out, m)
		}
	}
	return out
}

// Verifies citation-only repair publication, idempotent duplicate delivery,
// competing-correction rejection, and intent/session isolation.
func TestMidTurnNoteRepairPublishDuplicateAndIsolation(t *testing.T) {
	ctx := context.Background()
	h := newMidTurnRepairHarness(t)
	st := h.newTurnState("intent-1")

	carrier := api.Message{
		ID:        "carrier-mut-1",
		Role:      api.MessageRoleAssistant,
		Content:   "Updating app.go based on the read.",
		ToolCalls: []api.ToolCall{{ID: "call-w1", Name: "task", Args: map[string]any{"agent_type": "implement", "prompt": "mutate app.go"}}},
	}
	res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
	}, 0, 10, publishingSurface, "Update app.go", st, carrier, &modelcall.Completion{ToolCalls: carrier.ToolCalls})
	testutil.FailErr(t, "carrier turn", err)
	if !res.continueLoop || h.mutations != 1 {
		t.Fatalf("continue=%v mutations=%d, want true and 1 (history=%+v)", res.continueLoop, h.mutations, st.history)
	}
	if notes := countAgentNotes(t, h.repos, h.sess.ID); len(notes) != 0 {
		t.Fatalf("expected 0 notes while withheld, got %d", len(notes))
	}
	tok := h.lastToken(t)

	// 1. Valid citation-only repair publishes exactly one note with zero extra mutations.
	repairMsg := api.Message{
		ID:      "repair-msg-1",
		Role:    api.MessageRoleAssistant,
		Content: "[repair-note: " + tok + "]\nUpdating app.go based on the read [read#1].",
	}
	res, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 1, 10, publishingSurface, "Update app.go", st, repairMsg, &modelcall.Completion{})
	testutil.FailErr(t, "repair turn", err)
	if !res.continueLoop || res.breakLoop {
		t.Fatalf("repair turn should continue loop without closing turn: %+v", res)
	}
	if h.mutations != 1 {
		t.Fatalf("mutations = %d, want 1 (zero replay)", h.mutations)
	}
	notes := countAgentNotes(t, h.repos, h.sess.ID)
	if len(notes) != 1 || notes[0].ID != api.MidTurnNoteID(carrier.ID) || notes[0].NoteCarrierID != carrier.ID {
		t.Fatalf("unexpected published notes: %+v", notes)
	}
	if h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairPublishedCode) {
		t.Fatalf("expected published ack, got %+v", h.notices[len(h.notices)-1])
	}

	// 2. Duplicate accepted delivery after ack loss (same session & intent, same content)
	// MUST return idempotent success BEFORE rejecting non-pending status, with zero duplicate notes.
	dupMsg := api.Message{
		ID:      "repair-msg-dup",
		Role:    api.MessageRoleAssistant,
		Content: "[repair-note: " + tok + "]\nUpdating app.go based on the read [read#1].",
	}
	res, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 2, 10, publishingSurface, "Update app.go", st, dupMsg, &modelcall.Completion{})
	testutil.FailErr(t, "duplicate delivery turn", err)
	if !res.continueLoop || res.breakLoop {
		t.Fatalf("duplicate delivery should continue loop: %+v", res)
	}
	if h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairPublishedCode) {
		t.Fatalf("duplicate accepted delivery should replay published ack, got %+v", h.notices[len(h.notices)-1])
	}
	if len(countAgentNotes(t, h.repos, h.sess.ID)) != 1 || h.mutations != 1 {
		t.Fatalf("duplicate delivery created extra note or mutation")
	}

	// 3. Competing correction on the same published token cannot overwrite it.
	competing := api.Message{
		ID:      "repair-msg-compete",
		Role:    api.MessageRoleAssistant,
		Content: "[repair-note: " + tok + "]\nUpdating app.go based on the read [app.go:1].",
	}
	res, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 3, 10, publishingSurface, "Update app.go", st, competing, &modelcall.Completion{})
	testutil.FailErr(t, "competing correction turn", err)
	if !res.continueLoop || h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairStaleCode) {
		t.Fatalf("competing correction should be rejected as stale, got res=%+v notice=%+v", res, h.notices[len(h.notices)-1])
	}
	if after := countAgentNotes(t, h.repos, h.sess.ID); len(after) != 1 || after[0].Content != notes[0].Content {
		t.Fatalf("competing correction mutated published note: %+v", after)
	}

	// 4. Intent isolation: duplicate delivery under a new user intent MUST be rejected as stale.
	st.history = append(st.history, api.Message{ID: "intent-2", Role: api.MessageRoleUser, Content: "Next request"})
	wrongIntent := api.Message{
		ID:      "repair-msg-intent2",
		Role:    api.MessageRoleAssistant,
		Content: "[repair-note: " + tok + "]\nUpdating app.go based on the read [read#1].",
	}
	res, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 4, 10, publishingSurface, "Next request", st, wrongIntent, &modelcall.Completion{})
	testutil.FailErr(t, "wrong intent replay", err)
	if !res.continueLoop || h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairStaleCode) {
		t.Fatalf("cross-intent replay must be stale, got %+v", h.notices[len(h.notices)-1])
	}

	// 5. Session isolation: another session presenting tok MUST be rejected as stale.
	otherSess, err := h.repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create other session", err)
	otherSt := &promptLoopTurnState{history: h.baseHistory("intent-1")}
	crossSess := api.Message{
		ID:      "repair-msg-cross",
		Role:    api.MessageRoleAssistant,
		Content: "[repair-note: " + tok + "]\nUpdating app.go based on the read [read#1].",
	}
	res, err = h.loop.processPromptLoopAssistantTurn(ctx, otherSess, otherSess.ID, PromptRunInput{}, 0, 10, publishingSurface, "Update app.go", otherSt, crossSess, &modelcall.Completion{})
	testutil.FailErr(t, "cross session replay", err)
	if !res.continueLoop || h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairStaleCode) {
		t.Fatalf("cross-session replay must be stale, got %+v", h.notices[len(h.notices)-1])
	}
}

// Negative case: the carrier's own dispatched tool result CANNOT retroactively
// ground its preceding draft.
func TestMidTurnNoteRepairRejectsPostDispatchResult(t *testing.T) {
	ctx := context.Background()
	h := newMidTurnRepairHarness(t)
	h.mintOnWrite = true
	st := h.newTurnState("intent-1")

	carrier := api.Message{
		ID:        "carrier-boundary",
		Role:      api.MessageRoleAssistant,
		Content:   "Applying edit to app.go.",
		ToolCalls: []api.ToolCall{{ID: "call-w1", Name: "task", Args: map[string]any{"agent_type": "implement", "prompt": "mutate app.go"}}},
	}
	_, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
	}, 0, 10, publishingSurface, "Update app.go", st, carrier, &modelcall.Completion{ToolCalls: carrier.ToolCalls})
	testutil.FailErr(t, "carrier turn", err)
	if h.mutations != 1 || len(h.ledger.records) != 2 {
		t.Fatalf("expected carrier write to execute once and mint write#2 into live ledger, mutations=%d records=%d", h.mutations, len(h.ledger.records))
	}
	tok := h.lastToken(t)

	// Attempt to cite task#2, which was produced by the carrier's own tool call.
	badRepair := api.Message{
		ID:      "repair-post-dispatch",
		Role:    api.MessageRoleAssistant,
		Content: "[repair-note: " + tok + "]\nApplying edit to app.go [task#2].",
	}
	res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 1, 10, publishingSurface, "Update app.go", st, badRepair, &modelcall.Completion{})
	testutil.FailErr(t, "post-dispatch repair turn", err)
	if !res.continueLoop || res.breakLoop {
		t.Fatalf("invalid repair should continue loop: %+v", res)
	}
	if h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairInvalidCode) {
		t.Fatalf("expected invalid notice for post-dispatch citation, got %+v", h.notices[len(h.notices)-1])
	}
	if len(countAgentNotes(t, h.repos, h.sess.ID)) != 0 {
		t.Fatal("post-dispatch citation must not publish note")
	}

	// One invalid attempt exhausted the optional correction; a second attempt gets STALE.
	retryValid := api.Message{
		ID:      "repair-after-exhaust",
		Role:    api.MessageRoleAssistant,
		Content: "[repair-note: " + tok + "]\nApplying edit to app.go [read#1].",
	}
	_, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 2, 10, publishingSurface, "Update app.go", st, retryValid, &modelcall.Completion{})
	testutil.FailErr(t, "retry after exhaustion", err)
	if h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairStaleCode) {
		t.Fatalf("expected stale after exhaustion, got %+v", h.notices[len(h.notices)-1])
	}
}

// Pre-admission wait refusal creates zero leases and no repair target.
func TestMidTurnNoteRepairSkippedOnPreAdmissionWaitRefusal(t *testing.T) {
	ctx := context.Background()
	h := newMidTurnRepairHarness(t)
	st := h.newTurnState("intent-1")

	carrier := api.Message{
		ID:        "carrier-wait-1",
		Role:      api.MessageRoleAssistant,
		Content:   "Waiting for worker completion.",
		ToolCalls: []api.ToolCall{{ID: "call-wait-1", Name: "wait", Args: map[string]any{"timeout_ms": 60000}}},
	}
	_, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
	}, 0, 10, publishingSurface, "Update app.go", st, carrier, &modelcall.Completion{ToolCalls: carrier.ToolCalls})
	testutil.FailErr(t, "wait carrier turn", err)

	if h.waitLeases != 0 {
		t.Fatalf("pre-admission refused wait must create 0 leases, got %d", h.waitLeases)
	}
	pending, err := h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
	testutil.FailErr(t, "get pending repair", err)
	if pending != nil {
		t.Fatalf("expected no pending repair target for WAIT_HIDDEN_TEXT refusal, got %+v", pending)
	}
	if len(h.notices) == 0 {
		t.Fatal("expected MID_TURN_NOTE_UNGROUNDED notice")
	}
	if tok, _ := h.notices[0].data["mid_turn_repair_token"].(string); tok != "" {
		t.Fatalf("expected empty mid_turn_repair_token when wait is refused before admission, got %q", tok)
	}
}

// Mixed response executes neither tool nor note; ordinary continuation retires
// the pending target; literal fenced [repair-note: ...] is ignored as a control.
func TestMidTurnNoteRepairOptionalMixedAndLiteralMarkdown(t *testing.T) {
	ctx := context.Background()

	t.Run("mixed response executes neither tool nor note and exhausts target", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		st := h.newTurnState("intent-1")
		carrier := api.Message{
			ID:        "carrier-mix",
			Role:      api.MessageRoleAssistant,
			Content:   "Updating app.go.",
			ToolCalls: []api.ToolCall{{ID: "call-w1", Name: "task", Args: map[string]any{"agent_type": "implement", "prompt": "mutate app.go"}}},
		}
		_, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
			ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
		}, 0, 10, publishingSurface, "Update app.go", st, carrier, &modelcall.Completion{ToolCalls: carrier.ToolCalls})
		testutil.FailErr(t, "carrier", err)
		tok := h.lastToken(t)

		mixedCalls := []api.ToolCall{{ID: "call-w2", Name: "task", Args: map[string]any{"agent_type": "implement", "prompt": "mutate app.go"}}}
		mixedMsg := api.Message{
			ID:        "mixed-1",
			Role:      api.MessageRoleAssistant,
			Content:   "[repair-note: " + tok + "]\nUpdating app.go [read#1].",
			ToolCalls: mixedCalls,
		}
		res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
			ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
		}, 1, 10, publishingSurface, "Update app.go", st, mixedMsg, &modelcall.Completion{ToolCalls: mixedCalls})
		testutil.FailErr(t, "mixed turn", err)
		if !res.continueLoop || h.mutations != 1 {
			t.Fatalf("mixed turn must not run tools: continue=%v mutations=%d", res.continueLoop, h.mutations)
		}
		if len(countAgentNotes(t, h.repos, h.sess.ID)) != 0 {
			t.Fatal("mixed turn must not publish note")
		}
		last := h.notices[len(h.notices)-1]
		if last.observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairInvalidCode) || last.data["mid_turn_repair_reason"] != "mixed_tool_calls" {
			t.Fatalf("unexpected notice: %+v", last)
		}
		pending, err := h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
		testutil.FailErr(t, "get pending", err)
		if pending != nil {
			t.Fatalf("expected pending target exhausted, got %+v", pending)
		}
	})

	t.Run("ordinary continuation retires pending target", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		st := h.newTurnState("intent-1")
		carrier := api.Message{
			ID:        "carrier-cont",
			Role:      api.MessageRoleAssistant,
			Content:   "Updating app.go.",
			ToolCalls: []api.ToolCall{{ID: "call-w1", Name: "task", Args: map[string]any{"agent_type": "implement", "prompt": "mutate app.go"}}},
		}
		_, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
			ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
		}, 0, 10, publishingSurface, "Update app.go", st, carrier, &modelcall.Completion{ToolCalls: carrier.ToolCalls})
		testutil.FailErr(t, "carrier", err)

		nextCalls := []api.ToolCall{{ID: "call-w2", Name: "task", Args: map[string]any{"agent_type": "implement", "prompt": "mutate app.go"}}}
		nextMsg := api.Message{ID: "next-1", Role: api.MessageRoleAssistant, ToolCalls: nextCalls}
		_, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
			ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
		}, 1, 10, publishingSurface, "Update app.go", st, nextMsg, &modelcall.Completion{ToolCalls: nextCalls})
		testutil.FailErr(t, "ordinary continuation", err)
		if h.mutations != 2 {
			t.Fatalf("expected ordinary continuation to run new tool, mutations=%d", h.mutations)
		}
		pending, err := h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
		testutil.FailErr(t, "get pending", err)
		if pending != nil {
			t.Fatalf("ordinary continuation must retire pending target, got %+v", pending)
		}
	})

	t.Run("literal markdown repair header is not treated as control", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		st := h.newTurnState("intent-1")
		_, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-lit",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-lit",
			ScreenedDraftText:    "Updating app.go.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "seed pending", err)
		st.midTurnRepairPending = true

		fenced := api.Message{
			ID:      "fenced-1",
			Role:    api.MessageRoleAssistant,
			Content: "```markdown\n[repair-note: fake]\nUpdating app.go [read#1].\n```",
		}
		handled, _, err := h.loop.handleMidTurnNoteRepair(ctx, h.sess, h.sess.ID, publishingSurface, st, fenced, &modelcall.Completion{})
		testutil.FailErr(t, "handle literal markdown", err)
		if handled {
			t.Fatal("fenced [repair-note: ...] must NOT be handled as control")
		}
		pending, err := h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
		testutil.FailErr(t, "get pending", err)
		if pending != nil {
			t.Fatal("ordinary non-control turn should retire pending target")
		}
	})
}

// Restart restores only an eligible target; unavailable evidence cannot ground
// a correction; a stale token never closes the user turn.
func TestMidTurnNoteRepairRestartUnavailableEvidenceAndStaleTurn(t *testing.T) {
	ctx := context.Background()

	t.Run("restart restores same-intent pending target and retires mismatched or already-published", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		created, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-r1",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-r1",
			ScreenedDraftText:    "Working on it.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create pending", err)

		// Same intent, carrier is latest continuation, note not in history -> restored (remains pending).
		histEligible := append(h.baseHistory("intent-1"),
			api.Message{ID: "carrier-r1", Role: api.MessageRoleAssistant, Content: "Working on it."},
			api.Message{ID: "tool-res-r1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{AssistantMessageID: "carrier-r1"}},
		)
		stEligible := &promptLoopTurnState{history: histEligible}
		testutil.FailErr(t, "reconcile eligible", h.loop.reconcileMidTurnNoteRepairOnStart(ctx, h.sess, h.sess.ID, stEligible))
		pending, err := h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
		testutil.FailErr(t, "get pending after eligible restart", err)
		if pending == nil || pending.Token != created.Token || !stEligible.midTurnRepairPending {
			t.Fatalf("expected pending target preserved on eligible restart, got pending=%+v flag=%v", pending, stEligible.midTurnRepairPending)
		}

		// Intervening continuation after carrier retires the target on restart.
		histContinued := append(append([]api.Message(nil), histEligible...),
			api.Message{ID: "later-assistant", Role: api.MessageRoleAssistant, Content: "Continuing work."},
		)
		stContinued := &promptLoopTurnState{history: histContinued}
		testutil.FailErr(t, "reconcile intervening continuation", h.loop.reconcileMidTurnNoteRepairOnStart(ctx, h.sess, h.sess.ID, stContinued))
		pending, err = h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
		testutil.FailErr(t, "get pending after intervening continuation", err)
		if pending != nil || stContinued.midTurnRepairPending {
			t.Fatalf("intervening continuation before restart must retire target, got pending=%+v flag=%v", pending, stContinued.midTurnRepairPending)
		}

		// Different intent -> retired on restart.
		_, err = h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-r1b",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-r1b",
			ScreenedDraftText:    "Working on it.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create pending for intent test", err)
		stDiffIntent := &promptLoopTurnState{history: h.baseHistory("intent-2")}
		testutil.FailErr(t, "reconcile different intent", h.loop.reconcileMidTurnNoteRepairOnStart(ctx, h.sess, h.sess.ID, stDiffIntent))
		pending, err = h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
		testutil.FailErr(t, "get pending after different intent restart", err)
		if pending != nil {
			t.Fatalf("expected pending target retired for different intent, got %+v", pending)
		}

		// Already-published note in history -> retired on restart.
		_, err = h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-r2",
			IntentID:             "intent-2",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-r2",
			ScreenedDraftText:    "Working on it.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create second pending", err)
		histWithNote := append(h.baseHistory("intent-2"),
			api.Message{ID: "carrier-r2", Role: api.MessageRoleAssistant, Content: "Working on it."},
			api.Message{
				ID:            api.MidTurnNoteID("carrier-r2"),
				Role:          api.MessageRoleAssistant,
				Kind:          api.MessageKindAgentNote,
				NoteCarrierID: "carrier-r2",
				Content:       "Working on it [read#1].",
			},
		)
		stWithNote := &promptLoopTurnState{history: histWithNote}
		testutil.FailErr(t, "reconcile already published", h.loop.reconcileMidTurnNoteRepairOnStart(ctx, h.sess, h.sess.ID, stWithNote))
		pending, err = h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
		testutil.FailErr(t, "get pending after already-published restart", err)
		if pending != nil {
			t.Fatalf("expected pending target retired when note already in history, got %+v", pending)
		}
	})

	t.Run("unavailable evidence store cannot ground correction", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		st := h.newTurnState("intent-1")
		created, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-ev-err",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-ev-err",
			ScreenedDraftText:    "Updating app.go.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create pending", err)
		st.midTurnRepairPending = true

		h.ledger.err = errors.New("evidence store unavailable")
		repairMsg := api.Message{
			ID:      "repair-ev-err",
			Role:    api.MessageRoleAssistant,
			Content: "[repair-note: " + created.Token + "]\nUpdating app.go [read#1].",
		}
		res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 1, 10, publishingSurface, "Update app.go", st, repairMsg, &modelcall.Completion{})
		testutil.FailErr(t, "unavailable evidence turn", err)
		if !res.continueLoop || res.breakLoop {
			t.Fatalf("unavailable evidence must continue loop without closing: %+v", res)
		}
		last := h.notices[len(h.notices)-1]
		if last.observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairInvalidCode) || last.data["mid_turn_repair_reason"] != "evidence_unavailable" {
			t.Fatalf("expected evidence_unavailable invalid notice, got %+v", last)
		}
		if len(countAgentNotes(t, h.repos, h.sess.ID)) != 0 {
			t.Fatal("unavailable evidence must never publish a note")
		}
	})

	t.Run("stale token never closes turn or becomes final answer", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		st := h.newTurnState("intent-1")
		staleMsg := api.Message{
			ID:      "stale-1",
			Role:    api.MessageRoleAssistant,
			Content: "[repair-note: unknown-token]\nFinal looking text [read#1].",
		}
		res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 9, 10, publishingSurface, "Update app.go", st, staleMsg, &modelcall.Completion{})
		testutil.FailErr(t, "stale token turn", err)
		if !res.continueLoop || res.breakLoop {
			t.Fatalf("stale token must never close turn: %+v", res)
		}
		if st.lastAssistantID != "" || st.lastAssistantContent != "" {
			t.Fatalf("stale control must be retracted from lastAssistant: id=%q content=%q", st.lastAssistantID, st.lastAssistantContent)
		}
		if h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairStaleCode) {
			t.Fatalf("expected stale notice, got %+v", h.notices[len(h.notices)-1])
		}
	})
}

type spyRepairRepo struct {
	store.MidTurnNoteRepairRepository
	publishErr      error
	retireErr       error
	retireCalls     int
	onBeforePublish func()
}

func (f *spyRepairRepo) RetirePendingMidTurnNoteRepair(ctx context.Context, sessionID string) error {
	f.retireCalls++
	if f.retireErr != nil {
		return f.retireErr
	}
	return f.MidTurnNoteRepairRepository.RetirePendingMidTurnNoteRepair(ctx, sessionID)
}

func (f *spyRepairRepo) PublishMidTurnNoteRepairTx(ctx context.Context, sessionID, token, intentID string, note api.Message, contentSHA256, acceptedBodySHA256 string) error {
	if f.onBeforePublish != nil {
		f.onBeforePublish()
	}
	if f.publishErr != nil {
		return f.publishErr
	}
	return f.MidTurnNoteRepairRepository.PublishMidTurnNoteRepairTx(ctx, sessionID, token, intentID, note, contentSHA256, acceptedBodySHA256)
}

// Verifies that a stale mixed response referencing a replaced token blocks tools
// without exhausting the newer target, and that cancellation or storage errors
// cannot resurrect a retired or exhausted target.
func TestMidTurnNoteRepairMixedScopingCancellationAndStorageError(t *testing.T) {
	ctx := context.Background()

	t.Run("stale mixed response blocks tools without exhausting newer pending target B", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		st := h.newTurnState("intent-1")

		targetA, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-A",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-A",
			ScreenedDraftText:    "Draft A.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create target A", err)

		targetB, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-B",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-B",
			ScreenedDraftText:    "Draft B.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create target B", err)
		st.midTurnRepairPending = true

		// Send stale mixed response referencing retired token A + tool call.
		mixedCalls := []api.ToolCall{{ID: "call-stale-mix", Name: "task", Args: map[string]any{"agent_type": "implement", "prompt": "mutate app.go"}}}
		mixedA := api.Message{
			ID:        "mixed-A",
			Role:      api.MessageRoleAssistant,
			Content:   "[repair-note: " + targetA.Token + "]\nDraft A [read#1].",
			ToolCalls: mixedCalls,
		}
		res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
			ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
		}, 1, 10, publishingSurface, "Update app.go", st, mixedA, &modelcall.Completion{ToolCalls: mixedCalls})
		testutil.FailErr(t, "stale mixed A turn", err)
		if !res.continueLoop || h.mutations != 0 {
			t.Fatalf("stale mixed A must block tools: continue=%v mutations=%d", res.continueLoop, h.mutations)
		}

		// Target B must remain pending.
		pending, err := h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
		testutil.FailErr(t, "get pending B", err)
		if pending == nil || pending.Token != targetB.Token {
			t.Fatalf("expected target B to remain pending, got %+v", pending)
		}

		// Now valid repair for B publishes cleanly.
		validB := api.Message{
			ID:      "repair-B",
			Role:    api.MessageRoleAssistant,
			Content: "[repair-note: " + targetB.Token + "]\nDraft B [read#1].",
		}
		res, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 2, 10, publishingSurface, "Update app.go", st, validB, &modelcall.Completion{})
		testutil.FailErr(t, "valid repair B turn", err)
		if !res.continueLoop {
			t.Fatalf("expected continueLoop for valid B, got %+v", res)
		}
		notes := countAgentNotes(t, h.repos, h.sess.ID)
		if len(notes) != 1 || notes[0].ID != api.MidTurnNoteID("carrier-B") {
			t.Fatalf("expected target B published cleanly, got %+v", notes)
		}
	})

	t.Run("cancellation retires pending target and restart cannot resurrect it", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		st := &promptLoopTurnState{
			history:         h.baseHistory("intent-1"),
			turnBatchState:  turnBatchState{midTurnRepairPending: true},
			turnStreamState: turnStreamState{lastAssistantID: "carrier-cancel", lastAssistantContent: "canceled"},
		}
		created, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-cancel",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-cancel",
			ScreenedDraftText:    "Draft before cancel.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create pending", err)

		_, err = h.loop.finalizePromptLoopRun(ctx, h.sess, h.sess.ID, "coordinator", "Update app.go", 10, false, loopExitGracefulCancel, PromptRunInput{}, st)
		testutil.FailErr(t, "finalize on cancel", err)

		// Restart reconciliation cannot resurrect the retired target.
		testutil.FailErr(t, "reconcile after cancel", h.loop.reconcileMidTurnNoteRepairOnStart(ctx, h.sess, h.sess.ID, st))
		pending, err := h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
		testutil.FailErr(t, "get pending after cancel", err)
		if pending != nil {
			t.Fatalf("canceled target must stay retired, got %+v", pending)
		}

		// Attempting to use the retired token gets STALE.
		attempt := api.Message{
			ID:      "after-cancel",
			Role:    api.MessageRoleAssistant,
			Content: "[repair-note: " + created.Token + "]\nDraft before cancel [read#1].",
		}
		_, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 1, 10, publishingSurface, "Update app.go", st, attempt, &modelcall.Completion{})
		testutil.FailErr(t, "attempt retired token", err)
		if h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairStaleCode) {
			t.Fatalf("expected stale notice, got %+v", h.notices[len(h.notices)-1])
		}
	})

	t.Run("storage error on publish leaves no note and never resurrects exhausted target", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		st := h.newTurnState("intent-1")
		created, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-stor",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-stor",
			ScreenedDraftText:    "Draft with storage error.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create pending", err)

		// Exhaust the target first, then verify a storage-failing repo still rejects as stale (never resurrects).
		testutil.FailErr(t, "exhaust target", h.repos.MidTurnNoteRepairs.ExhaustPendingMidTurnNoteRepair(ctx, h.sess.ID, created.Token))
		h.loop.Closeout.Deps.MidTurnNoteRepairs = &spyRepairRepo{
			MidTurnNoteRepairRepository: h.repos.MidTurnNoteRepairs,
			publishErr:                  errors.New("disk I/O error"),
		}
		attempt := api.Message{
			ID:      "after-exhaust",
			Role:    api.MessageRoleAssistant,
			Content: "[repair-note: " + created.Token + "]\nDraft with storage error [read#1].",
		}
		res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 1, 10, publishingSurface, "Update app.go", st, attempt, &modelcall.Completion{})
		testutil.FailErr(t, "exhausted attempt", err)
		if !res.continueLoop || h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairStaleCode) {
			t.Fatalf("expected stale for exhausted target, got res=%+v notice=%+v", res, h.notices[len(h.notices)-1])
		}

		// Now test an active pending target encountering a storage error during atomic publish.
		created2, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-stor-2",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-stor-2",
			ScreenedDraftText:    "Draft 2.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create pending 2", err)
		st.midTurnRepairPending = true
		attempt2 := api.Message{
			ID:      "stor-err-2",
			Role:    api.MessageRoleAssistant,
			Content: "[repair-note: " + created2.Token + "]\nDraft 2 [read#1].",
		}
		_, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 2, 10, publishingSurface, "Update app.go", st, attempt2, &modelcall.Completion{})
		if err == nil || !strings.Contains(err.Error(), "disk I/O error") {
			t.Fatalf("expected storage error surfaced, got %v", err)
		}
		if len(countAgentNotes(t, h.repos, h.sess.ID)) != 0 {
			t.Fatal("failed atomic publish must not leave a note in transcript")
		}
	})
}

func TestMidTurnNoteRepairMalformedControlBlocksTools(t *testing.T) {
	ctx := context.Background()
	h := newMidTurnRepairHarness(t)
	st := h.newTurnState("intent-1")
	pending, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            h.sess.ID,
		CarrierID:            "carrier-mal",
		IntentID:             "intent-1",
		SurfaceID:            publishingSurface,
		ScreenedDraftRef:     "carrier-mal",
		ScreenedDraftText:    "Draft.",
		EvidenceBoundaryJSON: h.captureBoundary(t),
	})
	testutil.FailErr(t, "create pending", err)
	st.midTurnRepairPending = true

	calls := []api.ToolCall{{ID: "call-mal", Name: "task", Args: map[string]any{"agent_type": "implement", "prompt": "mutate"}}}
	malformed := api.Message{
		ID:        "malformed-1",
		Role:      api.MessageRoleAssistant,
		Content:   "[repair-note: ]\nDraft [read#1].",
		ToolCalls: calls,
	}
	res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
	}, 1, 10, publishingSurface, "Update app.go", st, malformed, &modelcall.Completion{ToolCalls: calls})
	testutil.FailErr(t, "malformed control turn", err)
	if !res.continueLoop || res.breakLoop || h.mutations != 0 {
		t.Fatalf("malformed control must block tools and continue: res=%+v mutations=%d", res, h.mutations)
	}
	last := h.notices[len(h.notices)-1]
	if last.observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairInvalidCode) || last.data["mid_turn_repair_reason"] != "malformed_control" {
		t.Fatalf("expected malformed_control invalid notice, got %+v", last)
	}
	stillPending, err := h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
	testutil.FailErr(t, "get pending", err)
	if stillPending == nil || stillPending.Token != pending.Token {
		t.Fatalf("malformed control must NOT exhaust valid pending target, got %+v", stillPending)
	}
}

func TestMidTurnNoteRepairEvictedEvidenceReplayVsUnpublished(t *testing.T) {
	ctx := context.Background()
	h := newMidTurnRepairHarness(t)
	st := h.newTurnState("intent-1")
	pubTarget, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            h.sess.ID,
		CarrierID:            "carrier-evict-pub",
		IntentID:             "intent-1",
		SurfaceID:            publishingSurface,
		ScreenedDraftRef:     "carrier-evict-pub",
		ScreenedDraftText:    "Updating app.go.",
		EvidenceBoundaryJSON: h.captureBoundary(t),
	})
	testutil.FailErr(t, "create pub target", err)
	st.midTurnRepairPending = true

	body := "Updating app.go [read#1]."
	first := api.Message{ID: "pub-1", Role: api.MessageRoleAssistant, Content: "[repair-note: " + pubTarget.Token + "]\n" + body}
	_, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 1, 10, publishingSurface, "Update app.go", st, first, &modelcall.Completion{})
	testutil.FailErr(t, "initial publish", err)

	// Evict all live evidence.
	h.ledger.records = nil
	h.ledger.err = errors.New("evidence evicted")

	// Duplicate accepted delivery on a published token succeeds via the durable digest.
	dup := api.Message{ID: "pub-dup", Role: api.MessageRoleAssistant, Content: "[repair-note: " + pubTarget.Token + "]\n" + body}
	res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 2, 10, publishingSurface, "Update app.go", st, dup, &modelcall.Completion{})
	testutil.FailErr(t, "duplicate after eviction", err)
	if !res.continueLoop || h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairPublishedCode) {
		t.Fatalf("duplicate accepted replay after evidence eviction must succeed, got res=%+v notice=%+v", res, h.notices[len(h.notices)-1])
	}

	// Competing body on published token after eviction MUST be rejected as STALE.
	compete := api.Message{ID: "pub-compete", Role: api.MessageRoleAssistant, Content: "[repair-note: " + pubTarget.Token + "]\nUpdating app.go [app.go:1]."}
	_, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 3, 10, publishingSurface, "Update app.go", st, compete, &modelcall.Completion{})
	testutil.FailErr(t, "competing after eviction", err)
	if h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairStaleCode) {
		t.Fatalf("competing body must be stale, got %+v", h.notices[len(h.notices)-1])
	}

	// Unpublished pending token with evicted evidence must fail.
	unpub, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            h.sess.ID,
		CarrierID:            "carrier-evict-unpub",
		IntentID:             "intent-1",
		SurfaceID:            publishingSurface,
		ScreenedDraftRef:     "carrier-evict-unpub",
		ScreenedDraftText:    "Another draft.",
		EvidenceBoundaryJSON: `{"handle_digests":{"read#1":"deadbeef"}}`,
	})
	testutil.FailErr(t, "create unpub", err)
	st.midTurnRepairPending = true
	unpubMsg := api.Message{ID: "unpub-1", Role: api.MessageRoleAssistant, Content: "[repair-note: " + unpub.Token + "]\nAnother draft [read#1]."}
	_, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 4, 10, publishingSurface, "Update app.go", st, unpubMsg, &modelcall.Completion{})
	testutil.FailErr(t, "unpublished with evicted evidence", err)
	if h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairInvalidCode) {
		t.Fatalf("unpublished repair with evicted evidence must fail, got %+v", h.notices[len(h.notices)-1])
	}
}

func TestMidTurnNoteRepairFailClosedRetirementAndOrdinaryTurnNoSQL(t *testing.T) {
	ctx := context.Background()
	h := newMidTurnRepairHarness(t)
	spy := &spyRepairRepo{MidTurnNoteRepairRepository: h.repos.MidTurnNoteRepairs}
	h.loop.Closeout.Deps.MidTurnNoteRepairs = spy
	st := h.newTurnState("intent-1")

	// Ordinary turn when no pending repair exists must NOT invoke RetirePendingMidTurnNoteRepair.
	ordinary := api.Message{ID: "ord-1", Role: api.MessageRoleAssistant, Content: "Regular response."}
	handled, _, err := h.loop.handleMidTurnNoteRepair(ctx, h.sess, h.sess.ID, publishingSurface, st, ordinary, &modelcall.Completion{})
	testutil.FailErr(t, "ordinary turn", err)
	if handled || spy.retireCalls != 0 {
		t.Fatalf("expected handled=false and 0 retire SQL calls on ordinary turn, got handled=%v retireCalls=%d", handled, spy.retireCalls)
	}

	// Fail closed when a pending target exists and retirement fails.
	st.midTurnRepairPending = true
	spy.retireErr = errors.New("retire write failed")
	_, _, err = h.loop.handleMidTurnNoteRepair(ctx, h.sess, h.sess.ID, publishingSurface, st, ordinary, &modelcall.Completion{})
	if err == nil || !strings.Contains(err.Error(), "retire write failed") {
		t.Fatalf("expected retirement error surfaced fail-closed, got %v", err)
	}

	// Canceled context fails closed.
	spy.retireErr = nil
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = h.loop.handleMidTurnNoteRepair(canceledCtx, h.sess, h.sess.ID, publishingSurface, st, ordinary, &modelcall.Completion{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled fail-closed, got %v", err)
	}
}

func TestMidTurnNoteRepairConcurrentReplacementAndInPlaceMutation(t *testing.T) {
	ctx := context.Background()

	t.Run("concurrent replacement during validation cannot commit stale target", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		st := h.newTurnState("intent-1")
		orig, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-race-1",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-race-1",
			ScreenedDraftText:    "Race draft 1.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create orig", err)
		st.midTurnRepairPending = true

		var replacement store.MidTurnNoteRepair
		spy := &spyRepairRepo{
			MidTurnNoteRepairRepository: h.repos.MidTurnNoteRepairs,
			onBeforePublish: func() {
				replacement, err = h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
					SessionID:            h.sess.ID,
					CarrierID:            "carrier-race-2",
					IntentID:             "intent-1",
					SurfaceID:            publishingSurface,
					ScreenedDraftRef:     "carrier-race-2",
					ScreenedDraftText:    "Race draft 2.",
					EvidenceBoundaryJSON: h.captureBoundary(t),
				})
				testutil.FailErr(t, "concurrent replacement", err)
			},
		}
		h.loop.Closeout.Deps.MidTurnNoteRepairs = spy

		attempt := api.Message{
			ID:      "race-attempt",
			Role:    api.MessageRoleAssistant,
			Content: "[repair-note: " + orig.Token + "]\nRace draft 1 [read#1].",
		}
		res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 1, 10, publishingSurface, "Update app.go", st, attempt, &modelcall.Completion{})
		testutil.FailErr(t, "concurrent race turn", err)
		if !res.continueLoop || h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairStaleCode) {
			t.Fatalf("stale target replaced during validation must fail as stale, got res=%+v notice=%+v", res, h.notices[len(h.notices)-1])
		}
		if len(countAgentNotes(t, h.repos, h.sess.ID)) != 0 {
			t.Fatal("stale target must not publish note after concurrent replacement")
		}
		pending, err := h.repos.MidTurnNoteRepairs.GetPendingMidTurnNoteRepair(ctx, h.sess.ID)
		testutil.FailErr(t, "get pending replacement", err)
		if pending == nil || pending.Token != replacement.Token {
			t.Fatalf("expected newer replacement target preserved, got %+v", pending)
		}
	})

	t.Run("in-place handle mutation behind reused handle cannot ground earlier draft", func(t *testing.T) {
		h := newMidTurnRepairHarness(t)
		st := h.newTurnState("intent-1")
		target, err := h.repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
			SessionID:            h.sess.ID,
			CarrierID:            "carrier-inplace",
			IntentID:             "intent-1",
			SurfaceID:            publishingSurface,
			ScreenedDraftRef:     "carrier-inplace",
			ScreenedDraftText:    "Checking app.go.",
			EvidenceBoundaryJSON: h.captureBoundary(t),
		})
		testutil.FailErr(t, "create target", err)
		st.midTurnRepairPending = true

		// Mutate read#1 in place after boundary capture.
		h.ledger.records[0].Body = []string{"package app // mutated in place after dispatch"}

		attempt := api.Message{
			ID:      "inplace-attempt",
			Role:    api.MessageRoleAssistant,
			Content: "[repair-note: " + target.Token + "]\nChecking app.go [read#1].",
		}
		res, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 1, 10, publishingSurface, "Update app.go", st, attempt, &modelcall.Completion{})
		testutil.FailErr(t, "in-place mutation turn", err)
		if !res.continueLoop || h.notices[len(h.notices)-1].observation != guidance.MidTurnObservation(guidance.MidTurnNoteRepairInvalidCode) {
			t.Fatalf("mutated handle must be rejected as invalid, got res=%+v notice=%+v", res, h.notices[len(h.notices)-1])
		}
		if len(countAgentNotes(t, h.repos, h.sess.ID)) != 0 {
			t.Fatal("mutated handle must not publish note")
		}
	})
}

func TestMidTurnNoteAndRepairBindSessionAreasWithoutWidening(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name           string
		repaired       bool
		scratchDir     string
		targetPath     string
		noteMention    string
		resolveForSess string
		wantBound      bool
	}{
		{
			name:           "ordinary_note_binds_session_scratch",
			repaired:       false,
			scratchDir:     "/tmp/pw-test/scratch/sess-alpha",
			targetPath:     "tmp/pw-test/scratch/sess-alpha/report.json",
			noteMention:    "$scratch/report.json",
			resolveForSess: "self",
			wantBound:      true,
		},
		{
			name:           "repaired_note_binds_varied_session_scratch",
			repaired:       true,
			scratchDir:     "/tmp/pw-test/scratch/sess-beta",
			targetPath:     "tmp/pw-test/scratch/sess-beta/report.json",
			noteMention:    "@scratch/report.json",
			resolveForSess: "self",
			wantBound:      true,
		},
		{
			name:           "mismatched_session_does_not_widen_repaired_note",
			repaired:       true,
			scratchDir:     "/tmp/pw-test/scratch/sess-other",
			targetPath:     "tmp/pw-test/scratch/sess-other/report.json",
			noteMention:    "@scratch/report.json",
			resolveForSess: "other-session-id",
			wantBound:      false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newMidTurnRepairHarness(t)
			areas := projectroot.SessionAreas{Scratch: tc.scratchDir}
			wantSession := h.sess.ID
			if tc.resolveForSess != "self" {
				wantSession = tc.resolveForSess
			}
			h.loop.Model.Deps.SessionAreasFor = func(_ context.Context, id string) projectroot.SessionAreas {
				if id == wantSession {
					return areas
				}
				return projectroot.SessionAreas{}
			}
			mentioned := api.NavigationTarget{
				ProjectID: testdbseed.DefaultProjectID,
				RootID:    "outside",
				Path:      tc.targetPath,
				EntryKind: api.NavigationEntryKindFile,
				FileID:    "fid-report",
			}
			unmentioned := api.NavigationTarget{
				ProjectID: testdbseed.DefaultProjectID,
				RootID:    "outside",
				Path:      strings.TrimPrefix(tc.scratchDir, "/") + "/unmentioned.json",
				EntryKind: api.NavigationEntryKindFile,
				FileID:    "fid-unmentioned",
			}
			st := h.newTurnState("intent-" + tc.name)
			st.output = modelOutputState{
				sourceContext: &api.SourceContext{
					Locations: []api.NavigationTarget{mentioned, unmentioned},
				},
			}

			if !tc.repaired {
				carrier := api.Message{
					ID:        "carrier-ord-" + tc.name,
					Role:      api.MessageRoleAssistant,
					Content:   "Checked " + tc.noteMention + " and ignored /etc/passwd [read#1].",
					ToolCalls: []api.ToolCall{{ID: "call-1", Name: "task", Args: map[string]any{"agent_type": "implement", "prompt": "check"}}},
				}
				_, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
					ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
				}, 0, 10, publishingSurface, "Check report", st, carrier, &modelcall.Completion{ToolCalls: carrier.ToolCalls})
				testutil.FailErr(t, "ordinary carrier turn", err)
			} else {
				carrier := api.Message{
					ID:        "carrier-rep-" + tc.name,
					Role:      api.MessageRoleAssistant,
					Content:   "Checked " + tc.noteMention + " and ignored /etc/passwd.",
					ToolCalls: []api.ToolCall{{ID: "call-1", Name: "task", Args: map[string]any{"agent_type": "implement", "prompt": "check"}}},
				}
				_, err := h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{
					ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}},
				}, 0, 10, publishingSurface, "Check report", st, carrier, &modelcall.Completion{ToolCalls: carrier.ToolCalls})
				testutil.FailErr(t, "withheld carrier turn", err)
				tok := h.lastToken(t)
				repair := api.Message{
					ID:      "repair-" + tc.name,
					Role:    api.MessageRoleAssistant,
					Content: "[repair-note: " + tok + "]\nChecked " + tc.noteMention + " and ignored /etc/passwd [read#1].",
				}
				_, err = h.loop.processPromptLoopAssistantTurn(ctx, h.sess, h.sess.ID, PromptRunInput{}, 1, 10, publishingSurface, "Check report", st, repair, &modelcall.Completion{})
				testutil.FailErr(t, "repair turn", err)
				if h.mutations != 1 {
					t.Fatalf("mutations = %d, want 1 (no replay)", h.mutations)
				}
			}

			notes := countAgentNotes(t, h.repos, h.sess.ID)
			if len(notes) != 1 {
				t.Fatalf("published notes = %d, want 1", len(notes))
			}
			got := notes[0].SourceContext
			if tc.wantBound {
				if got == nil || len(got.Locations) != 1 || got.Locations[0] != mentioned {
					t.Fatalf("note SourceContext = %+v, want only %+v", got, mentioned)
				}
			} else if got != nil && len(got.Locations) != 0 {
				t.Fatalf("mismatched session note SourceContext = %+v, want empty", got)
			}
		})
	}
}
