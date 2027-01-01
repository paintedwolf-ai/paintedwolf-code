package promptloop

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/limits"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestReorderToolBatchExecutionPutsTerminalToolsLast(t *testing.T) {
	calls := []api.ToolCall{
		{Name: "wait", Args: map[string]any{"timeout_ms": 60_000}},
		{Name: "read", Args: map[string]any{"path": "x.go"}},
	}
	got := reorderToolBatchExecution(batchTestRegistry(t, "wait", "read"), calls)
	if len(got) != 2 || got[0].Name != "read" || got[1].Name != "wait" {
		t.Fatalf("got = %+v", got)
	}
}

func TestSanitizeToolCallsForExecutionPreservesRepeatableStatefulCalls(t *testing.T) {
	calls := []api.ToolCall{
		{ID: "ts1", Name: "terminal_send", Args: map[string]any{"session_id": "term-1", "keys": []any{"Down"}}},
		{ID: "ts2", Name: "terminal_send", Args: map[string]any{"session_id": "term-1", "keys": []any{"Down"}}},
		{ID: "ts2", Name: "terminal_send", Args: map[string]any{"session_id": "term-1", "keys": []any{"Down"}}},
		{ID: "pa1", Name: "page_act", Args: map[string]any{"page_id": "p1", "action": "press", "key": "ArrowDown"}},
		{ID: "pa2", Name: "page_act", Args: map[string]any{"page_id": "p1", "action": "press", "key": "ArrowDown"}},
		{ID: "w1", Name: "write", Args: map[string]any{"path": "log.txt", "content": "line\n", "append": true}},
		{ID: "w2", Name: "write", Args: map[string]any{"path": "log.txt", "content": "line\n", "append": true}},
		{ID: "wo1", Name: "write", Args: map[string]any{"path": "out.txt", "content": "same"}},
		{ID: "wo2", Name: "write", Args: map[string]any{"path": "out.txt", "content": "same"}},
	}
	got := sanitizeToolCallsForExecution(calls)
	gotIDs := make([]string, len(got))
	for i, c := range got {
		gotIDs[i] = c.ID
	}
	wantIDs := []string{"ts1", "ts2", "pa1", "pa2", "w1", "w2", "wo1"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("sanitized IDs = %v, want %v (duplicate ID ts2 and overwrite wo2 dropped)", gotIDs, wantIDs)
	}
}

func TestWaitVisibilityAtBatchBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		note, park bool
	}{
		{"hidden answer", "The build is still running", false, false},
		{"silent wait", "", false, true},
		{"note covers text", "The build is still running", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := toolstest.NewRegistry()
			waitRuns := 0
			testutil.FailErr(t, "register wait", reg.Register("wait", func(_ context.Context, _ map[string]any, ctx tools.ToolContext) (string, error) {
				waitRuns++
				ctx.Effects.Out.Completion = &api.ToolCompletion{Operation: "wait", State: "parked", ResourceKind: "wait"}
				return `{"status":"sleeping"}`, nil
			}))
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context:    ContextDeps{Tools: reg},
				Projection: ProjectionDeps{AppendMessages: func(context.Context, string, ...api.Message) error { return nil }},
				Tools: ToolsDeps{PolicyCode: stockPolicyCode, BeforeToolRun: func(_ context.Context, sess *api.Session, history []api.Message, tool string, _ map[string]any) (string, bool, error) {
					gc := oar.NewGuardContext()
					guard.ObserveWaitVisibility(t.Context(), sess, history, tool, nil, true, gc)
					if oartest.EvaluateHasCode(t, gc, oar.AnchorCoordinatorPreInvoke, policycode.WaitHiddenText.String()) {
						return "", false, guidance.NewRefusal(policycode.WaitHiddenText, "")
					}
					return "", false, nil
				}},
			})
			calls := []api.ToolCall{{ID: "wait-1", Name: "wait", Args: map[string]any{"timeout_ms": 60000}}}
			sess := &api.Session{ID: "coordinator", Posture: api.SessionPostureBuild}
			history := []api.Message{{ID: "assistant-1", Role: api.MessageRoleAssistant, Content: tc.text, ToolCalls: calls}}
			if tc.note {
				history = append(history, api.Message{ID: api.MidTurnNoteID("assistant-1"), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: tc.text})
			}
			batchResult, err := loop.Batch.executeToolCallsInTurn(context.Background(), sess, sess.ID, calls,
				tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"}}, history, "investigate", "assistant-1", "", nil)
			history = batchResult.history
			parked := batchResult.breakToolLoop
			testutil.FailErr(t, "execute wait batch", err)
			if parked != tc.park || (waitRuns == 1) != tc.park {
				t.Fatalf("parked=%v, wait invocations=%d, want park=%v", parked, waitRuns, tc.park)
			}
			if !tc.park {
				found := false
				for _, msg := range history {
					if msg.ToolResult != nil && msg.ToolResult.Tool == "wait" && msg.ToolResult.Outcome == api.ToolResultOutcomeRejected {
						found = true
					}
				}
				if !found {
					t.Fatal("blocked wait must retain a rejected result")
				}
			}
		})
	}
}

const publishingSurface = "implement_routing"

// midTurnLedgerStub is the coordinator ledger a real session would hold. Records
// minted during a test appear only when the test adds them, so a pending handle
// stays unobserved.
type midTurnLedgerStub struct {
	records []evidence.Record
	err     error
	legsErr error
}

func (s *midTurnLedgerStub) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	if s.err != nil {
		return evidence.Ledger{}, s.err
	}
	return evidence.AssembleLedger(s.records), nil
}

func (s *midTurnLedgerStub) WorkerLegs(context.Context, string, time.Time) ([]guidance.EvidenceLeg, error) {
	if s.legsErr != nil {
		return nil, s.legsErr
	}
	return nil, nil
}

func (s *midTurnLedgerStub) WatchMatches(context.Context, string, time.Time) ([]string, error) {
	return nil, nil
}

type midTurnHarness struct {
	loop *PromptLoop
	reg  *toolstest.Registry
	// plan replaces the surface's own tools.
	plan           func() toolsurface.Plan
	ledger         *midTurnLedgerStub
	appended       []api.Message
	order          []string
	appendFn       func(api.Message) error
	notices        []string
	lastRejectData map[string]map[string]any
	friction       int
	kick           string
	sess           *api.Session
	// refuseTask makes the dispatch fail its own validation.
	refuseTask bool
	// budget is the real grounding budget when a test needs its arithmetic.
	budget *closeouts.Service
}

// newMidTurnHarness runs real publication and the real wait observation. Its
// wait refusal stands in for OAR, which TestBeforeWaitReadsSurfaceAndDurableNotes covers.
func newMidTurnHarness(t *testing.T, surfaceID string) *midTurnHarness {
	t.Helper()
	h := &midTurnHarness{ledger: &midTurnLedgerStub{}, sess: &api.Session{ID: "coordinator", Posture: api.SessionPostureBuild}}
	reg := toolstest.NewRegistry()
	h.reg = reg
	testutil.FailErr(t, "register recall", reg.Register("recall", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		h.order = append(h.order, "recall")
		return `{"ok":true}`, nil
	}))
	testutil.FailErr(t, "register task", reg.Register("task", func(_ context.Context, _ map[string]any, ctx tools.ToolContext) (string, error) {
		if h.refuseTask {
			return "", guidance.NewRefusal(policycode.ToolArgsInvalid, "refused")
		}
		h.order = append(h.order, "task")
		ctx.Effects.Out.Dispatch = &api.WorkerDispatch{WorkerID: "w1", AgentType: "explore"}
		return `{"job_id":"w1","status":"enqueued"}`, nil
	}))
	testutil.FailErr(t, "register wait", reg.Register("wait", func(_ context.Context, _ map[string]any, ctx tools.ToolContext) (string, error) {
		h.order = append(h.order, "wait")
		ctx.Effects.Out.Completion = &api.ToolCompletion{Operation: "wait", State: "parked", ResourceKind: "wait"}
		return `{"status":"sleeping"}`, nil
	}))
	h.loop = NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{Tools: reg},
		Projection: ProjectionDeps{AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
			for _, msg := range msgs {
				if h.appendFn != nil {
					if err := h.appendFn(msg); err != nil {
						return err
					}
				}
				h.appended = append(h.appended, msg)
				if api.IsAgentNoteMessage(msg) {
					h.order = append(h.order, "note")
				}
			}
			return nil
		}},
		Closeout: CloseoutDeps{
			EvidenceLedger: h.ledger,

			EvaluateMidTurnNote: func(_ context.Context, _ *api.Session, gc *oar.GuardContext) error {
				h.notices = append(h.notices, gc.Rejection.RejectObservation)
				h.lastRejectData = gc.RejectData
				return nil
			}, CloseoutTrackingDeps: CloseoutTrackingDeps{RecordGroundingFriction: func(context.Context, string) (guidance.GroundingFriction, error) {
				h.friction++
				if h.budget != nil {
					return h.budget.RecordGroundingFriction(context.Background(), h.sess.ID)
				}
				return guidance.GroundingFriction{Remaining: 3}, nil
			},

				RenderHostKick: func(_ context.Context, _ prompts.Reader, id string, data map[string]any) (string, error) {
					h.kick = id
					workers, _ := data["workers"].([]guidance.MidTurnWorkerFact)
					parts := []string{"Worker status from the host:"}
					for _, worker := range workers {
						parts = append(parts, worker.AgentType+": "+worker.Status)
					}
					return strings.Join(parts, "\n"), nil
				}},
		},
		Tools: ToolsDeps{
			PolicyCode: stockPolicyCode,
			BeforeToolRun: func(_ context.Context, sess *api.Session, history []api.Message, tool string, args map[string]any) (string, bool, error) {
				gc := oar.NewGuardContext()
				guard.ObserveWaitVisibility(t.Context(), sess, history, tool, args, surfaceID == publishingSurface, gc)
				if gc.Session.UnpublishedToolTextPending {
					return "", false, guidance.NewRefusal(policycode.WaitHiddenText, "unpublished")
				}
				return "", false, nil
			},
			// A successful call mints what the real ledger would, once it ran.
			CommitEvidenceToolResult: func(_ context.Context, _ string, _ *api.Session, tool string, _ map[string]any, output evidence.ToolOutput, _ string, _ evidence.DeliveryCheck) (string, string, error) {
				if tool != "task" {
					return "", output.Body, nil
				}
				handle := "task#1"
				h.ledger.records = append(h.ledger.records, evidence.Record{Handle: handle, Kind: "task", Shape: evidence.ShapeStructuredEvent, Body: []string{output.Body}})
				return handle, output.Body, nil
			},
		},
	})
	return h
}

// respond runs one model response through the real batch.
func (h *midTurnHarness) respond(t *testing.T, history []api.Message, surfaceID, id, text string, calls ...string) ([]api.Message, bool) {
	t.Helper()
	toolCalls := make([]api.ToolCall, 0, len(calls))
	for i, name := range calls {
		toolCalls = append(toolCalls, api.ToolCall{ID: id + "-" + string(rune('a'+i)), Name: name, Args: map[string]any{"timeout_ms": 60000, "path": "a.go"}})
	}
	history = append(history, api.Message{ID: id, Role: api.MessageRoleAssistant, Content: text, ToolCalls: toolCalls})
	st := midTurnState(t, surfaceID)
	if h.plan != nil {
		st.turnToolPlan = h.plan()
	}
	batch, err := h.loop.Batch.executeToolCallsInTurn(context.Background(), h.sess, h.sess.ID, toolCalls,
		tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}}, history, "go", id, surfaceID, st)
	testutil.FailErr(t, "execute batch", err)
	return batch.history, batch.breakToolLoop
}

// midTurnState carries the tool plan a coordinator turn compiles for its surface.
func midTurnState(t *testing.T, surfaceID string) *promptLoopTurnState {
	t.Helper()
	st := &promptLoopTurnState{}
	if surfaceID == "" {
		st.reader = testCoordinatorReader(t)
		return st
	}
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "compile tool plans", err)
	st.turnToolPlan = plans[surfaceID]
	host, err := testHostFacts(t.Context(), &api.Session{}, prompts.CoordinatorProfileID)
	testutil.FailErr(t, "host facts", err)
	st.reader, err = prompts.NewReader(host, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID, SurfaceID: surfaceID, Plan: st.turnToolPlan, Offered: st.turnToolPlan.ImmediateNames(),
	})
	testutil.FailErr(t, "turn reader", err)
	return st
}

func midTurnUser() api.Message {
	return api.Message{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "go"}
}

func noteFor(history []api.Message, carrierID string) (api.Message, bool) {
	for _, msg := range history {
		if msg.ID == api.MidTurnNoteID(carrierID) {
			return msg, true
		}
	}
	return api.Message{}, false
}

func refusedWaits(history []api.Message) int {
	n := 0
	for _, msg := range history {
		if msg.ToolResult != nil && msg.ToolResult.Tool == "wait" && msg.ToolResult.Outcome == api.ToolResultOutcomeRejected {
			n++
		}
	}
	return n
}

// The failure this design exists to end: text hidden, the coordinator told it
// had not communicated, and wait refused forever. Every model behaviour below
// must leave the wait running within the repair bound.
func TestWaitAfterDispatchCannotLoop(t *testing.T) {
	const bound = 8 // Below BlockedLoopRejectCap's reach in every branch.
	for _, tc := range []struct {
		name string
		next func(step int) string
	}{
		{"repeats the same uncited text", func(int) string { return "Worker started, waiting." }},
		{"changes its uncited text", func(step int) string { return "Waiting, attempt " + string(rune('a'+step)) }},
		{"goes silent", func(int) string { return "" }},
		{"cites a handle that never existed", func(int) string { return "Done [task#99]." }},
		{"writes malformed syntax", func(int) string { return "See [read#3:9-2]." }},
		{"parrots only the old framing", func(int) string { return "⟦D:model:internal_step_note⟧\n⟦D⟧" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMidTurnHarness(t, publishingSurface)
			history, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c0", "Dispatching a worker.", "task")
			if _, ok := noteFor(history, "c0"); !ok {
				t.Fatal("pre-evidence update did not publish")
			}
			history, parked := h.respond(t, history, publishingSurface, "c1", "Worker started, waiting.", "wait")
			if parked {
				t.Fatal("uncited update after a dispatch must not pass silently")
			}
			if len(h.notices) != 1 || h.notices[0] != strings.ToLower(policycode.MidTurnNoteUngrounded.String()) {
				t.Fatalf("notices = %v", h.notices)
			}
			steps := 1
			for !parked {
				if steps >= bound {
					t.Fatalf("wait still refused after %d responses", steps)
				}
				history, parked = h.respond(t, history, publishingSurface, "r"+string(rune('a'+steps)), tc.next(steps), "wait")
				steps++
			}
			if got := refusedWaits(history); got > limits.DefaultWaitVisibilityRepairs {
				t.Fatalf("refused waits = %d, bound %d", got, limits.DefaultWaitVisibilityRepairs)
			}
			var hostNote *api.Message
			for i := range history {
				if api.IsAgentNoteMessage(history[i]) && history[i].Origin == api.MessageOriginHost {
					hostNote = &history[i]
				}
			}
			if hostNote == nil || !strings.Contains(hostNote.Content, "explore: started") || hostNote.NoteCarrierID == "" {
				t.Fatalf("host progress note missing: %+v", hostNote)
			}
			if !strings.Contains(strings.Join(h.notices, ","), strings.ToLower(policycode.MidTurnNoteWaitFallback.String())) {
				t.Fatalf("fallback not recorded: %v", h.notices)
			}
		})
	}
}

// An update may cite the result of every tool that observes something.
func TestAnUpdateMayCiteTheResultBeforeIt(t *testing.T) {
	for tool, result := range map[string]string{
		"python":     `{"execution_id":"e1","exit_code":0,"stdout":"pages: 1\n"}`,
		"view_image": `{"format":"png","width":40,"height":20,"text":"Total"}`,
		"view_video": `{"duration_ms":900,"frames":[0,300]}`,
		"page_act":   `{"id":"p1","action_results":[{"effect":{"requests":1}}]}`,
		"page_close": `{"id":"p1","closed":true}`,
	} {
		t.Run(tool, func(t *testing.T) {
			h := newMidTurnHarness(t, publishingSurface)
			h.plan = func() toolsurface.Plan { return toolsurface.Compile([]string{tool, "recall"}, nil) }
			testutil.FailErr(t, "register "+tool, h.reg.Register(tool, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				return result, nil
			}))
			h.recordEvidence()
			history, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c0", "Checking.", tool)
			if len(h.ledger.records) != 1 {
				t.Fatalf("the result minted %d records", len(h.ledger.records))
			}
			history, _ = h.respond(t, history, publishingSurface, "c1", "It is as expected ["+h.ledger.records[0].Handle+"].", "recall")
			note, ok := noteFor(history, "c1")
			if !ok || note.Grounding == nil || len(note.Grounding.CitedEvidence) != 1 || note.Grounding.CitedEvidence[0].Handle != h.ledger.records[0].Handle {
				t.Fatalf("update = %+v, notices %v", note, h.notices)
			}
		})
	}
}

// An instruction that reaches a running round is accepted work like a new round, so
// the text after it may cite that receipt.
func TestAnUpdateMayCiteAnAcceptedInstruction(t *testing.T) {
	for _, outcome := range api.AllWorkerInstructOutcomeValues() {
		t.Run(string(outcome), func(t *testing.T) {
			h := newMidTurnHarness(t, publishingSurface)
			h.plan = func() toolsurface.Plan { return toolsurface.Compile([]string{"instruct_worker", "recall"}, nil) }
			testutil.FailErr(t, "register instruct_worker", h.reg.Register("instruct_worker", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
				tctx.Effects.Out.Instruction = &api.WorkerInstructReceipt{Outcome: outcome, Round: 2, InstructionSeq: 3}
				if outcome == api.WorkerInstructOutcomeStarted {
					tctx.Effects.Out.Dispatch = &api.WorkerDispatch{WorkerID: "w1"}
				}
				return `{"worker":"parser","outcome":"` + string(outcome) + `","round":2}`, nil
			}))
			h.recordEvidence()
			history, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c0", "Changing the course.", "instruct_worker")
			history, _ = h.respond(t, history, publishingSurface, "c1", "The worker has the new instruction [task#1].", "recall")
			note, ok := noteFor(history, "c1")
			if !ok || note.Grounding == nil || len(note.Grounding.CitedEvidence) != 1 || note.Grounding.CitedEvidence[0].Handle != "task#1" {
				t.Fatalf("update = %+v, notices %v", note, h.notices)
			}
		})
	}
}

// recordEvidence mints each result's record as the evidence catalog declares it.
func (h *midTurnHarness) recordEvidence() {
	h.loop.Batch.Tools.Deps.CommitEvidenceToolResult = func(_ context.Context, _ string, _ *api.Session, tool string, args map[string]any, output evidence.ToolOutput, _ string, _ evidence.DeliveryCheck) (string, string, error) {
		rec := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, tool, args, output)
		if rec.Kind == "" {
			return "", output.Body, nil
		}
		rec.Handle = evidence.FormatHandle(rec.Kind, len(h.ledger.records)+1)
		h.ledger.records = append(h.ledger.records, rec)
		return rec.Handle, output.Body, nil
	}
}

// A refused call proves nothing and prints no handle; the landing that then succeeds
// prints one the update may cite.
func TestALandingAfterARefusedOneCanBeCited(t *testing.T) {
	h := newMidTurnHarness(t, publishingSurface)
	h.plan = func() toolsurface.Plan {
		return toolsurface.Compile([]string{"preview_overlay", "promote_overlay", "recall"}, nil)
	}
	testutil.FailErr(t, "register preview_overlay", h.reg.Register("preview_overlay", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return `{"mode":"preview","merge_status":"pending"}`, nil
	}))
	refuse := true
	testutil.FailErr(t, "register promote_overlay", h.reg.Register("promote_overlay", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		if refuse {
			return "", guidance.NewRefusal(policycode.ToolArgsInvalid, "refused")
		}
		return `{"mode":"merge","merge_status":"merged"}`, nil
	}))
	h.recordEvidence()
	history, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c0", "Looking at it.", "preview_overlay")
	history, _ = h.respond(t, history, publishingSurface, "c1", "The preview is clean.", "promote_overlay")
	refuse = false
	history, _ = h.respond(t, history, publishingSurface, "c2", "It was refused, trying again.", "promote_overlay")
	if _, ok := noteFor(history, "c2"); ok {
		t.Fatal("an update published on a refused call")
	}
	history, _ = h.respond(t, history, publishingSurface, "c3", "It has landed [overlay_receipt#2].", "recall")
	note, ok := noteFor(history, "c3")
	if !ok || note.Grounding == nil || len(note.Grounding.CitedEvidence) != 1 || note.Grounding.CitedEvidence[0].Handle != "overlay_receipt#2" {
		t.Fatalf("update = %+v, notices %v", note, h.notices)
	}
}

// The ordinary recovery: the handle the dispatch printed publishes at once.
func TestNoteRightAfterDispatchPublishes(t *testing.T) {
	h := newMidTurnHarness(t, publishingSurface)
	history, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c0", "Dispatching a worker.", "task")
	history, parked := h.respond(t, history, publishingSurface, "c1", "Worker started [task#1], waiting on it.", "wait")
	if !parked || refusedWaits(history) != 0 {
		t.Fatalf("parked=%v refused=%d", parked, refusedWaits(history))
	}
	note, ok := noteFor(history, "c1")
	if !ok || note.Content != "Worker started, waiting on it." || note.NoteCarrierID != "c1" || note.Grounding == nil || !note.Grounding.Traced {
		t.Fatalf("note = %+v", note)
	}
	cited := note.Grounding.CitedEvidence
	if len(cited) != 1 || cited[0].Handle != "task#1" || cited[0].Path != "" {
		t.Fatalf("expected one citation to the pathless dispatch receipt: %+v", cited)
	}
}

// A dispatch that was refused mints nothing to cite.
func TestRefusedDispatchProducesNoCitableRecord(t *testing.T) {
	h := newMidTurnHarness(t, publishingSurface)
	h.refuseTask = true
	history, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c0", "Dispatching.", "task")
	if len(h.ledger.records) != 0 {
		t.Fatalf("refused dispatch minted %+v", h.ledger.records)
	}
	for _, msg := range history {
		if len(msg.EvidenceHandles) > 0 {
			t.Fatalf("refused dispatch carries handles: %+v", msg)
		}
	}
}

func TestToolEvidenceEligibleRequiresAcceptedDispatch(t *testing.T) {
	succeeded := toolInvocation{facts: guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeCompleted}}
	if toolEvidenceEligible(succeeded, "task", nil) {
		t.Fatal("a task result without a dispatch outcome is not a dispatch record")
	}
	succeeded.captures.dispatch = &api.WorkerDispatch{WorkerID: " "}
	if toolEvidenceEligible(succeeded, "task", nil) {
		t.Fatal("a dispatch needs worker identity")
	}
	succeeded.captures.dispatch = &api.WorkerDispatch{WorkerID: "w1"}
	if !toolEvidenceEligible(succeeded, "task", nil) {
		t.Fatal("an accepted dispatch records evidence")
	}
}

func TestPublicationPrecedesToolsAndToolsAlwaysRun(t *testing.T) {
	seeded := []evidence.Record{{Handle: "read#3", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go", LineRanges: []evidence.LineRange{{Start: 40, End: 50}}}}
	observed := api.Message{ID: "t0", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#3"}, ToolResult: &api.ToolResult{Tool: "read"}}
	for _, tc := range []struct {
		name     string
		text     string
		observed bool
		note     bool
		notice   string
		friction int
	}{
		{name: "AC-MID-03 cited update commits before the tool", text: "Found it in [read#3:42].", observed: true, note: true},
		{name: "AC-MID-04 uncited withholds and the tool runs", text: "Still looking.", observed: true, notice: policycode.MidTurnNoteUngrounded.String()},
		{name: "AC-MID-05 invalid withholds and the tool runs", text: "See [read#9:1].", observed: true, notice: policycode.MidTurnNoteHandleUnground.String(), friction: 1},
		{name: "AC-MID-13 parroted header is no text", text: "⟦D:model:internal_step_note⟧\n"},
		{name: "AC-MID-13 empty step is ordinary", text: " \n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMidTurnHarness(t, publishingSurface)
			h.ledger.records = seeded
			history := []api.Message{midTurnUser()}
			if tc.observed {
				history = append(history, observed)
			}
			out, _ := h.respond(t, history, publishingSurface, "c1", tc.text, "recall")
			want := []string{"recall"}
			if tc.note {
				want = []string{"note", "recall"}
			}
			if strings.Join(h.order, ",") != strings.Join(want, ",") {
				t.Fatalf("order = %v, want %v", h.order, want)
			}
			if _, ok := noteFor(out, "c1"); ok != tc.note {
				t.Fatalf("note published = %v", ok)
			}
			if tc.notice == "" && len(h.notices) != 0 || tc.notice != "" && (len(h.notices) != 1 || h.notices[0] != strings.ToLower(tc.notice)) {
				t.Fatalf("notices = %v, want one %s", h.notices, tc.notice)
			}
			if h.friction != tc.friction {
				t.Fatalf("friction = %d, want %d", h.friction, tc.friction)
			}
			if !tc.note && guard.DeriveWaitVisibility(t.Context(), out).Unpublished != (tc.notice != "") {
				t.Fatalf("debt = %+v", guard.DeriveWaitVisibility(t.Context(), out))
			}
		})
	}
}

// A reader sees the note above the calls it introduces, so the note is stored
// before the carrier's calls reach the transcript.
func TestNoteIsStoredBeforeItsCarrierShows(t *testing.T) {
	seeded := []evidence.Record{{Handle: "read#3", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go", LineRanges: []evidence.LineRange{{Start: 40, End: 50}}}}
	observed := api.Message{ID: "t0", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#3"}, ToolResult: &api.ToolResult{Tool: "read"}}
	for _, tc := range []struct {
		name string
		text string
		want []string
	}{
		{name: "published text", text: "Found it in [read#3:42].", want: []string{"note", "carrier", "recall"}},
		{name: "withheld text", text: "See [read#9:1].", want: []string{"carrier", "recall"}},
		{name: "no text", text: "", want: []string{"carrier", "recall"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMidTurnHarness(t, publishingSurface)
			h.ledger.records = seeded
			h.loop.Projection.Deps.UpdateMessage = func(_ context.Context, _, id string, msg api.Message) error {
				if id == "c1" && msg.Visibility == api.MessageVisibilityTranscript {
					h.order = append(h.order, "carrier")
				}
				return nil
			}
			toolCalls := []api.ToolCall{{ID: "c1-a", Name: "recall", Args: map[string]any{"path": "a.go"}}}
			history := []api.Message{midTurnUser(), observed, {
				ID: "c1", Role: api.MessageRoleAssistant, Visibility: api.MessageVisibilityInternal, Content: tc.text, ToolCalls: toolCalls,
			}}
			_, err := h.loop.Batch.executeToolCallsInTurn(context.Background(), h.sess, h.sess.ID, toolCalls,
				tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}}, history, "go", "c1", publishingSurface, midTurnState(t, publishingSurface))
			testutil.FailErr(t, "execute batch", err)
			if !slices.Equal(h.order, tc.want) {
				t.Fatalf("order = %v, want %v", h.order, tc.want)
			}
		})
	}
}

// AC-MID-02, MC-INV-07: a response cannot cite the dispatch its own call has not
// made. The text is withheld and charged, and the dispatch still runs.
func TestPendingDispatchCannotBeCitedBesideItsOwnCall(t *testing.T) {
	h := newMidTurnHarness(t, publishingSurface)
	out, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c1", "Started [task#1].", "task")
	if strings.Join(h.order, ",") != "task" {
		t.Fatalf("order = %v, want the dispatch alone", h.order)
	}
	if _, ok := noteFor(out, "c1"); ok {
		t.Fatal("a predicted handle published")
	}
	if len(h.notices) != 1 || h.notices[0] != strings.ToLower(policycode.MidTurnNoteHandleUnground.String()) || h.friction != 1 {
		t.Fatalf("notices = %v, friction = %d", h.notices, h.friction)
	}
	if !guard.DeriveWaitVisibility(t.Context(), out).Unpublished {
		t.Fatal("withheld text left no debt")
	}
}

func TestMidTurnNoteAttachesSameTurnUncreditedReasonAndQuery(t *testing.T) {
	const directQuery = `sqlite3 -readonly "$db/records.db" "SELECT message_id, body FROM messages"`
	h := newMidTurnHarness(t, publishingSurface)
	h.sess.CurrentTurn = 1
	evidence.ClearUncreditedRecords(h.sess.ID)
	t.Cleanup(func() { evidence.ClearUncreditedRecords(h.sess.ID) })
	evidence.RecordUncreditedRecord(h.sess.ID, evidence.UncreditedRecordEntry{
		Relation:     "messages",
		EvidenceKind: "recall",
		Reason:       "aggregated",
		Database:     `"$db/records.db"`,
		Query:        directQuery,
		ProgramID:    "prog-mid-1",
		Turn:         1,
	})
	evidence.BindUncreditedCommandHandle(h.sess.ID, "prog-mid-1", "command#1")

	basePrograms := toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, map[string]map[string]bool{"sqlite3": {"query": true}})
	st := midTurnState(t, publishingSurface)
	st.turnToolPlan = st.turnToolPlan.Promote("command")
	st.offeredToolNames = append(st.offeredToolNames, "command")
	st.turnPrograms = basePrograms.WithRecordRelations(func(string, string) bool { return true })
	toolCalls := []api.ToolCall{{ID: "c1-a", Name: "recall", Args: map[string]any{"path": "a.go"}}}
	history := []api.Message{midTurnUser(), {
		ID: "c1", Role: api.MessageRoleAssistant, Visibility: api.MessageVisibilityInternal, Content: "Observed [command#1].", ToolCalls: toolCalls,
	}}
	_, err := h.loop.Batch.executeToolCallsInTurn(context.Background(), h.sess, h.sess.ID, toolCalls,
		tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}}, history, "go", "c1", publishingSurface, st)
	testutil.FailErr(t, "execute batch with uncredited mid-turn note", err)

	data := h.lastRejectData[policycode.MidTurnNoteHandleUnground.String()]
	if data["citation_uncredited_reason"] != "aggregated" || data["citation_uncredited_query"] != directQuery {
		t.Fatalf("mid-turn note reject data = %+v, want aggregated + directQuery", data)
	}
}

// AC-MID-14, AC-MID-19: private text is neither published nor owed.
func TestPrivateTextPublishesNothingAndOwesNothing(t *testing.T) {
	for _, tc := range []struct {
		name, surface, tool string
		worker              bool
	}{
		{"synthesis surface", "implement_synthesis", "recall", false},
		{"root session on no surface", "", "wait", false},
		{"worker on a publishing surface", publishingSurface, "wait", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMidTurnHarness(t, tc.surface)
			if tc.worker {
				h.sess.ParentSessionID = "parent"
			}
			out, _ := h.respond(t, []api.Message{midTurnUser()}, tc.surface, "c1", "Private thought.", tc.tool)
			if strings.Join(h.order, ",") != tc.tool {
				t.Fatalf("private text changed the batch: %v", h.order)
			}
			if _, ok := noteFor(out, "c1"); ok || len(h.notices) != 0 || h.friction != 0 {
				t.Fatalf("published=%v notices=%v friction=%d", ok, h.notices, h.friction)
			}
		})
	}
}

// AC-MID-10: a failed commit claims nothing and runs nothing; a duplicate is the
// earlier commit, which is reused.
func TestNoteStorageOutcomes(t *testing.T) {
	t.Run("storage failure stops before any tool", func(t *testing.T) {
		h := newMidTurnHarness(t, publishingSurface)
		boom := errors.New("disk full")
		h.appendFn = func(msg api.Message) error {
			if api.IsAgentNoteMessage(msg) {
				return boom
			}
			return nil
		}
		history := []api.Message{midTurnUser(), {ID: "c1", Role: api.MessageRoleAssistant, Content: "Starting.", ToolCalls: []api.ToolCall{{ID: "e", Name: "recall"}}}}
		out, err := h.loop.Batch.executeToolCallsInTurn(context.Background(), h.sess, h.sess.ID, history[1].ToolCalls,
			tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID}}, history, "go", "c1", publishingSurface, midTurnState(t, publishingSurface))
		if !errors.Is(err, boom) || len(h.order) != 0 {
			t.Fatalf("err=%v order=%v", err, h.order)
		}
		if _, ok := noteFor(out.history, "c1"); ok || !guard.DeriveWaitVisibility(t.Context(), out.history).Unpublished {
			t.Fatal("a failed commit must stay unpublished")
		}
	})
	t.Run("duplicate reuses the committed note", func(t *testing.T) {
		h := newMidTurnHarness(t, publishingSurface)
		h.appendFn = func(msg api.Message) error {
			if api.IsAgentNoteMessage(msg) {
				return store.ErrDuplicateMessageID
			}
			return nil
		}
		out, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c1", "Starting.", "recall")
		if _, ok := noteFor(out, "c1"); !ok || strings.Join(h.order, ",") != "recall" {
			t.Fatalf("order=%v", h.order)
		}
	})
	t.Run("a note already in history is not published twice", func(t *testing.T) {
		h := newMidTurnHarness(t, publishingSurface)
		existing := api.Message{ID: api.MidTurnNoteID("c1"), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "Starting."}
		out, _ := h.respond(t, []api.Message{midTurnUser(), existing}, publishingSurface, "c1", "Starting.", "recall")
		count := 0
		for _, msg := range out {
			if msg.ID == existing.ID {
				count++
			}
		}
		if count != 1 || strings.Join(h.order, ",") != "recall" {
			t.Fatalf("count=%d order=%v", count, h.order)
		}
	})
}

// M7: evidence that cannot be read is not an empty ledger. Reading it as empty
// would publish uncited text as pre-evidence speech.
func TestUnreadableLedgerNeverPublishesAsExempt(t *testing.T) {
	for _, tc := range []struct {
		name         string
		ledger, legs error
	}{
		{"session ledger", errors.New("ledger offline"), nil},
		{"worker legs", nil, errors.New("legs offline")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMidTurnHarness(t, publishingSurface)
			h.ledger.err, h.ledger.legsErr = tc.ledger, tc.legs
			out, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c1", "Starting.", "recall")
			if _, ok := noteFor(out, "c1"); ok || strings.Join(h.order, ",") != "recall" {
				t.Fatalf("published=%v order=%v", ok, h.order)
			}
			if h.friction != 0 {
				t.Fatalf("a host read failure charged the model: %d", h.friction)
			}
			if !guard.DeriveWaitVisibility(t.Context(), out).Unpublished {
				t.Fatal("unpublished text must be owed")
			}
			if len(h.notices) != 1 || h.notices[0] != guidance.MidTurnObservation(policycode.MidTurnNoteEvidenceUnreadable.String()) {
				t.Fatalf("a host read failure must say so: %v", h.notices)
			}
		})
	}
}

// With no worker facts the host has nothing true to say, so the wait is silent.
func TestExhaustedRepairWithoutFactsPermitsSilentWait(t *testing.T) {
	h := newMidTurnHarness(t, publishingSurface)
	h.ledger.records = []evidence.Record{{Handle: "read#3", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go", LineRanges: []evidence.LineRange{{Start: 1, End: 2}}}}
	history := []api.Message{midTurnUser(), {ID: "t0", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#3"}, ToolResult: &api.ToolResult{Tool: "read"}}}
	parked := false
	for step := 0; !parked; step++ {
		if step > limits.DefaultWaitVisibilityRepairs+1 {
			t.Fatal("wait never permitted")
		}
		history, parked = h.respond(t, history, publishingSurface, "c"+string(rune('a'+step)), "Still uncited.", "wait")
	}
	for _, msg := range history {
		if api.IsAgentNoteMessage(msg) {
			t.Fatalf("host invented speech: %+v", msg)
		}
	}
	if h.kick != "" {
		t.Fatalf("rendered %q with no facts", h.kick)
	}
}

// Decision 004: the audit parses the screened revision, the bytes that publish.
// History can hold the raw overlay of a redacted carrier, so redaction may shift
// spans or change a token after the raw text would have validated.
func TestMidTurnAuditParsesTheScreenedRevision(t *testing.T) {
	observed := []api.Message{
		midTurnUser(),
		{ID: "call", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "r1", Name: "read"}}},
		{ID: "result", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#1"}, ToolResult: &api.ToolResult{ToolCallID: "r1", Tool: "read", Outcome: api.ToolResultOutcomeCompleted}},
	}
	cases := []struct {
		name, secret, text, want string
	}{
		{name: "redaction shifts the citation's span", secret: "s3cret", text: "The key s3cret lives at [read#1:2].", want: "The key [redacted] lives at [a.go:2](a.go#L2)."},
		{name: "screened command citation in running prose", secret: "s3cret", text: "The key s3cret was reported by [command#23].", want: "The key [redacted] was reported by."},
		{name: "redaction removes the citation", secret: "read#1:2", text: "The key lives at [read#1:2].", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newMidTurnHarness(t, publishingSurface)
			h.ledger.records = []evidence.Record{{
				Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go",
				Body: []string{"1|one", "2|two"}, LineRanges: []evidence.LineRange{{Start: 1, End: 2}},
			}, {Handle: "command#23", Kind: "command", Shape: evidence.ShapeCommand, Body: []string{"ok"}}}
			h.loop.Projection.Deps.RedactMessageForStorage = func(_ context.Context, msg api.Message) (api.Message, bool) {
				if !strings.Contains(msg.Content, tc.secret) {
					return msg, false
				}
				msg.Content = strings.ReplaceAll(msg.Content, tc.secret, "[redacted]")
				return msg, true
			}
			history, _ := h.respond(t, observed, publishingSurface, "c1", tc.text, "recall")
			note, ok := noteFor(history, "c1")
			// Without its citation the text cites nothing and stays withheld.
			if ok != (tc.want != "") || note.Content != tc.want || ok && (note.Grounding == nil || !note.Grounding.Traced) {
				t.Fatalf("note = %q grounding %+v, want %q", note.Content, note.Grounding, tc.want)
			}
		})
	}
}

// A host progress note is labelled data for the model, not its own speech.
func TestHostProgressNoteProjectsAsHostData(t *testing.T) {
	h := newMidTurnHarness(t, publishingSurface)
	history, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c0", "Dispatching.", "task")
	history, _ = h.respond(t, history, publishingSurface, "c1", "Uncited.", "wait")
	history, parked := h.respond(t, history, publishingSurface, "c2", "Still uncited.", "wait")
	if !parked {
		t.Fatal("wait must proceed after repair")
	}
	var host api.Message
	for _, msg := range api.FilterPromptHistory(history) {
		if api.IsAgentNoteMessage(msg) && msg.Origin == api.MessageOriginHost {
			host = msg
		}
	}
	if host.ID == "" {
		t.Fatal("host note missing from model history")
	}
	projected := transcript.Project([]api.Message{host})
	got := projected[len(projected)-1].Content
	if !strings.HasPrefix(got, "Data from host:\n") || !strings.Contains(got, "explore: started") {
		t.Fatalf("host note projection = %q", got)
	}
	if strings.Contains(host.Content, "Uncited") {
		t.Fatal("the host must not repeat the model's unpublished text")
	}
}

type rootSessionStub struct{}

func (rootSessionStub) Get(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id}, nil
}

// AC-MID-15: narration costs closeout nothing; an invalid reference spends the
// one pool closeouts draw on, with the closeout limits themselves unchanged.
func TestMidTurnTextAgainstTheCloseoutRepairBudget(t *testing.T) {
	observed := api.Message{ID: "t0", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#3"}, ToolResult: &api.ToolResult{Tool: "read"}}
	for _, tc := range []struct {
		name, text string
		steps      int
		charged    int
	}{
		{"uncited narration across many tool steps", "Now checking the next file.", 3 * limits.DefaultGroundingRejectsPerCycle, 0},
		{"invalid citations", "See [read#9:1].", 2, 2},
		{"malformed syntax", "See [read#3:9-2].", 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMidTurnHarness(t, publishingSurface)
			h.budget = closeouts.New(rootSessionStub{})
			h.ledger.records = []evidence.Record{{Handle: "read#3", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go", LineRanges: []evidence.LineRange{{Start: 1, End: 9}}}}
			history := []api.Message{midTurnUser(), observed}
			for step := range tc.steps {
				history, _ = h.respond(t, history, publishingSurface, "c"+strconv.Itoa(step), tc.text, "recall")
			}
			if len(h.order) != tc.steps || len(h.notices) != tc.steps {
				t.Fatalf("tools ran %d, notices %d, want %d of each", len(h.order), len(h.notices), tc.steps)
			}
			if h.friction != tc.charged {
				t.Fatalf("charged %d, want %d", h.friction, tc.charged)
			}
			// The closeout's own first rejection sees whatever the note audit left.
			friction, _ := h.budget.RecordGroundingFriction(context.Background(), h.sess.ID)
			got := friction.Remaining
			if want := limits.DefaultGroundingRejectsPerCycle - tc.charged - 1; got != want {
				t.Fatalf("closeout budget remaining = %d, want %d", got, want)
			}
		})
	}
}

func countNotices(h *midTurnHarness, code string) int {
	n := 0
	for _, notice := range h.notices {
		if notice == guidance.MidTurnObservation(code) {
			n++
		}
	}
	return n
}

// The fallback notice belongs to a debt, not to each wait. It survives a restart
// because it derives from durable rows.
func TestWaitWorkspaceNoticeFiresOncePerDebt(t *testing.T) {
	h := newMidTurnHarness(t, publishingSurface)
	h.ledger.records = []evidence.Record{{Handle: "read#3", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go", LineRanges: []evidence.LineRange{{Start: 1, End: 9}}}}
	history := []api.Message{midTurnUser(), {ID: "t0", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#3"}, ToolResult: &api.ToolResult{Tool: "read"}}}
	step := func(id, text string, wantParked bool, wantFallbacks int) {
		t.Helper()
		var parked bool
		history, parked = h.respond(t, history, publishingSurface, id, text, "wait")
		if parked != wantParked {
			t.Fatalf("%s: parked = %v", id, parked)
		}
		if got := countNotices(h, policycode.MidTurnNoteWaitFallback.String()); got != wantFallbacks {
			t.Fatalf("%s: fallback notices = %d, want %d: %v", id, got, wantFallbacks, h.notices)
		}
	}
	step("c1", "Uncited.", false, 0)
	step("c2", "", true, 1)
	step("c3", "", true, 1)
	step("c4", "", true, 1)
	// A fresh process reads the same rows and stays quiet.
	h = newMidTurnHarness(t, publishingSurface)
	h.ledger.records = []evidence.Record{{Handle: "read#3", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go", LineRanges: []evidence.LineRange{{Start: 1, End: 9}}}}
	step("c5", "", true, 0)
	// Newer unpublished text is new debt.
	step("c6", "New uncited text.", true, 1)
	step("c7", "", true, 1)
	// A note settles everything, and later silence owes nothing.
	step("c8", "Published [read#3:2].", true, 1)
	step("c9", "", true, 1)
	if _, ok := noteFor(history, "c8"); !ok {
		t.Fatal("cited update did not publish")
	}
}

// A model that never cites must not produce a stream of host speech, even as
// worker facts change and each host note clears the debt it answered.
func TestHostProgressNoteAtMostOncePerIntent(t *testing.T) {
	h := newMidTurnHarness(t, publishingSurface)
	history, _ := h.respond(t, []api.Message{midTurnUser()}, publishingSurface, "c0", "Dispatching.", "task")
	hostNotes := func() int {
		n := 0
		for _, msg := range history {
			if api.IsAgentNoteMessage(msg) && msg.Origin == api.MessageOriginHost {
				n++
			}
		}
		return n
	}
	for cycle := range 6 {
		history = append(history, api.Message{ID: "w" + strconv.Itoa(cycle), Role: api.MessageRoleUser, Visibility: api.MessageVisibilityInternal,
			WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "w" + strconv.Itoa(cycle), AgentType: "explore", Status: "completed"}})
		history, _ = h.respond(t, history, publishingSurface, "a"+strconv.Itoa(cycle), "Uncited, attempt "+strconv.Itoa(cycle), "wait")
		history, _ = h.respond(t, history, publishingSurface, "b"+strconv.Itoa(cycle), "Uncited again "+strconv.Itoa(cycle), "wait")
	}
	if got := hostNotes(); got != 1 {
		t.Fatalf("host notes in one intent = %d", got)
	}
	// A new request is a new conversation with the person.
	history = append(history, api.Message{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "again"})
	history, _ = h.respond(t, history, publishingSurface, "d0", "Dispatching.", "task")
	history, _ = h.respond(t, history, publishingSurface, "d1", "Uncited.", "wait")
	history, _ = h.respond(t, history, publishingSurface, "d2", "Uncited.", "wait")
	if got := hostNotes(); got != 2 {
		t.Fatalf("host notes after a new intent = %d", got)
	}
}

// A note binds a mentioned path in its own session's areas and no other's.
func TestMidTurnNoteBindsItsOwnSessionAreas(t *testing.T) {
	h := newMidTurnHarness(t, publishingSurface)
	h.loop.Model.Deps.SessionAreasFor = func(_ context.Context, id string) projectroot.SessionAreas {
		if id == h.sess.ID {
			return projectroot.SessionAreas{Scratch: "/tmp/pw-test/scratch/alpha"}
		}
		return projectroot.SessionAreas{}
	}
	mentioned := api.NavigationTarget{ProjectID: "p1", RootID: "outside", Path: "tmp/pw-test/scratch/alpha/report.json", EntryKind: api.NavigationEntryKindFile, FileID: "f1"}
	other := mentioned
	other.Path, other.FileID = "tmp/pw-test/scratch/alpha/unmentioned.json", "f2"
	st := &promptLoopTurnState{output: modelOutputState{sourceContext: &api.SourceContext{Locations: []api.NavigationTarget{mentioned, other}}}}
	for id, want := range map[string]int{h.sess.ID: 1, "another-session": 0} {
		got := h.loop.Closeout.midTurnNoteSourceContext(t.Context(), id, "Checked $scratch/report.json.", st)
		if got != nil {
			n := len(got.Locations)
			if n != want || n == 1 && got.Locations[0] != mentioned {
				t.Fatalf("%s: locations = %+v, want %d", id, got.Locations, want)
			}
		} else if want != 0 {
			t.Fatalf("%s: nothing bound", id)
		}
	}
}

// The model takes its own text for something the user read unless it is told
// otherwise: withheld text has exactly one notice and no note, shown text has a note
// and no notice, whatever became of the calls beside it.
func TestTextIsEitherShownOrTheModelIsTold(t *testing.T) {
	read := evidence.Record{Handle: "read#3", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "a.go", LineRanges: []evidence.LineRange{{Start: 1, End: 9}}}
	observed := api.Message{ID: "t0", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#3"}, ToolResult: &api.ToolResult{Tool: "read"}}
	texts := []struct {
		name, text string
		unreadable bool
		code       string
	}{
		{"cited", "Found it [read#3:2].", false, ""},
		{"uncited", "Running the full suite.", false, policycode.MidTurnNoteUngrounded.String()},
		{"unresolved", "See [read#9:1].", false, policycode.MidTurnNoteHandleUnground.String()},
		{"malformed", "See [read#3:9-2].", false, policycode.MidTurnNoteInvalidSyntax.String()},
		{"evidence unreadable", "Found it [read#3:2].", true, policycode.MidTurnNoteEvidenceUnreadable.String()},
	}
	refusedWait := api.Message{ID: "w0", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "wait", Outcome: api.ToolResultOutcomeRejected, Codes: []string{policycode.WaitHiddenText.String()}}}
	unread := &noticeerr.UnreadError{Fact: "stop state", Cause: errors.New("offline")}
	exhausted := slices.Concat(
		[]api.Message{{ID: "old", Role: api.MessageRoleAssistant, Content: "Earlier.", ToolCalls: []api.ToolCall{{ID: "old-a", Name: "wait"}}}},
		slices.Repeat([]api.Message{refusedWait}, limits.DefaultWaitVisibilityRepairs))
	settings := []struct {
		name, call string
		before     []api.Message
		runnable   error
		ends       error  // what the batch returns
		code       string // replaces the text's own code
	}{
		{name: "ordinary call", call: "recall"},
		{name: "beside wait", call: "wait"},
		{name: "beside a wait no longer refused", call: "wait", code: policycode.MidTurnNoteWaitFallback.String(), before: exhausted},
		{name: "a wait no longer refused that cannot start", call: "wait", runnable: unread, ends: unread, before: exhausted},
		{name: "batch that cannot start", call: "recall", runnable: unread, ends: unread},
		{name: "run that was stopped", call: "recall", runnable: errors.New("run stopped")},
	}
	for _, in := range settings {
		for _, tc := range texts {
			t.Run(in.name+"/"+tc.name, func(t *testing.T) {
				h := newMidTurnHarness(t, publishingSurface)
				h.ledger.records = []evidence.Record{read}
				if tc.unreadable {
					h.ledger.err = errors.New("offline")
				}
				h.loop.Control.Deps.AssertRunnable = func(context.Context, string) error { return in.runnable }
				calls := []api.ToolCall{{ID: "c1-a", Name: in.call, Args: map[string]any{"timeout_ms": 60000}}}
				history := append(append([]api.Message{midTurnUser(), observed}, in.before...), api.Message{ID: "c1", Role: api.MessageRoleAssistant, Content: tc.text, ToolCalls: calls})
				batch, err := h.loop.Batch.executeToolCallsInTurn(t.Context(), h.sess, h.sess.ID, calls,
					tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: h.sess.ID, Agent: "coordinator"}}, history, "go", "c1", publishingSurface, midTurnState(t, publishingSurface))
				if !errors.Is(err, in.ends) {
					t.Fatalf("batch error = %v, want %v", err, in.ends)
				}
				if !slices.ContainsFunc(batch.history, func(m api.Message) bool { return m.ToolResult != nil && m.ToolResult.ToolCallID == "c1-a" }) {
					t.Fatal("the call has no result")
				}
				want := []string{}
				if tc.code != "" {
					want = append(want, guidance.MidTurnObservation(cmp.Or(in.code, tc.code)))
				}
				if _, shown := noteFor(batch.history, "c1"); shown != (tc.code == "") || !slices.Equal(h.notices, want) {
					t.Fatalf("shown = %v, notices = %v, want %v", shown, h.notices, want)
				}
			})
		}
	}
}
