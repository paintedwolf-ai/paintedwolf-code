package promptloop_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/session/closeoutevidence"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	ws := watch.NewStore(repos.DB(), clock)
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
	deps.Context.PromptTurnSurface = func(string) string { return "implement_investigate" }
	deps.Context.BuildMessages = func(ctx context.Context, s *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
		reqSeq++
		d, err := delivery.PrepareWatches(ctx, s, fmt.Sprintf("req-%d", reqSeq))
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
	deps.Context.CommitTurnContext = func(ctx context.Context, sessionID, _ string) error {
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

		owner := watch.Owner{ProjectID: h.session.ProjectID, SessionID: h.session.ID}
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

		owner := watch.Owner{ProjectID: h.session.ProjectID, SessionID: h.session.ID}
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
// a note citing [watch_match#1] is published as traced.
func TestPromptLoopWakeTurnFirstTextMidTurnNoteRequiresCitation(t *testing.T) {
	setupWakeTurn := func(t *testing.T, completions ...*modelcall.Completion) (*watchPromptHarness, []api.Message) {
		t.Helper()
		h := newWatchPromptHarness(t, completions...)
		wakeOpenedAt := h.clock.Now()
		h.clock.Advance(time.Second)

		owner := watch.Owner{ProjectID: h.session.ProjectID, SessionID: h.session.ID}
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
			DispatchTurn: func(_ context.Context, _, _, text string, onAdmitted func() error) error {
				wakeText = text
				return onAdmitted()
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
		_, msgs := h.run(t, history)
		for _, m := range msgs {
			if api.IsAgentNoteMessage(m) {
				t.Fatalf("expected uncited wake-turn note to be withheld, but published %+v", m)
			}
		}
		if len(h.noteWithheld) != 1 || h.noteWithheld[0] != "mid_turn_note_ungrounded" {
			t.Fatalf("withheld codes = %v, want [mid_turn_note_ungrounded]", h.noteWithheld)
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
