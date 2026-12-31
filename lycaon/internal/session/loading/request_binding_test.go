package loading

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type requestReceipts struct {
	Turns
	rows []store.TurnLoadReceipt
	err  error
}

func (r requestReceipts) ListTurnLoadReceiptsForTurns(context.Context, []string) ([]store.TurnLoadReceipt, error) {
	return r.rows, r.err
}

type requestWorker struct {
	task *api.WorkerTask
	err  error
}

func (w requestWorker) Get(string) (*api.WorkerTask, bool) { return w.task, w.task != nil }
func (w requestWorker) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	return w.task, w.task != nil, w.err
}

func TestTurnRequestRetainsResolvedWorkflowAndRecordedDecision(t *testing.T) {
	history := []api.Message{{ID: "opening", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "/build", WorkflowRunID: "run"}, {ID: "foreign", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "unrelated", WorkflowRunID: "other"}}
	resolved := workflowfacts.ResolvedWorkflowRequest{RunID: "run", OpeningMessageID: "opening", Text: "Build the requested API"}
	for _, tc := range []struct {
		name string
		rows []store.TurnLoadReceipt
		err  error
		want bool
	}{
		{name: "unrecorded", want: true}, {name: "request only", rows: []store.TurnLoadReceipt{{Trigger: store.TurnLoadTriggerRequest}}, want: true}, {name: "recorded", rows: []store.TurnLoadReceipt{{Trigger: store.TurnLoadTriggerTurn}}}, {name: "unreadable", err: errors.New("database unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{turnStore: requestReceipts{rows: tc.rows, err: tc.err}}
			opening, text, ok := s.Request(t.Context(), promptinput.Input{TurnKind: turnkind.User}, history, "", resolved)
			if ok != tc.want {
				t.Fatalf("request decided=%v", ok)
			}
			if ok && (opening != "opening" || text != resolved.Text) {
				t.Fatalf("request=%s %q", opening, text)
			}
		})
	}
	s := &Service{workerQueue: requestWorker{task: &api.WorkerTask{ID: "job", ParentSessionID: "parent", ChildSessionID: "child", AgentType: "implementer", Brief: "Original charter", LegID: "leg", Prompt: "Scoped follow-up"}}}
	child := &api.Session{ID: "child", ParentSessionID: "parent", AgentType: "implementer"}
	text, ok, err := s.WorkerRequest(t.Context(), child, "", "opening", []api.Message{{ID: "opening", WorkerID: "job"}})
	testutil.FailErr(t, "worker request", err)
	if !ok || text != "Scoped follow-up" {
		t.Fatalf("worker request=%q ok=%v", text, ok)
	}
	child.ParentSessionID = "foreign"
	if _, ok, err = s.WorkerRequest(t.Context(), child, "job", "", nil); err != nil || ok {
		t.Fatalf("assignment crossed parent session: ok=%v err=%v", ok, err)
	}

	// Continuation jobs leave Prompt empty; WorkerRequest returns the worker's
	// standing brief from its records even when job.Brief holds a work ID or
	// LegID is set.
	child.ParentSessionID = "parent"
	cont := &Service{workerQueue: requestWorker{task: &api.WorkerTask{
		ID: "job-cont", ParentSessionID: "parent", ChildSessionID: "child",
		AgentType: "implementer", Brief: "work-unit-42", LegID: "leg-1", Prompt: "",
	}}}
	cont.SetWorkerBriefs(func(_ context.Context, jobID string) (string, bool, error) {
		if jobID == "job-cont" {
			return "Implement the parser cleanly", true, nil
		}
		return "", false, nil
	})
	text, ok, err = cont.WorkerRequest(t.Context(), child, "job-cont", "", nil)
	testutil.FailErr(t, "continuation worker request", err)
	if !ok || text != "Implement the parser cleanly" {
		t.Fatalf("continuation worker request = (%q, %v), want standing brief", text, ok)
	}
	// If records lookup fails or returns no brief for a continuation job,
	// WorkerRequest returns no request rather than falling back to job.Brief.
	cont.SetWorkerBriefs(func(context.Context, string) (string, bool, error) { return "", false, nil })
	text, ok, err = cont.WorkerRequest(t.Context(), child, "job-cont", "", nil)
	testutil.FailErr(t, "continuation worker request on brief miss", err)
	if ok || text != "" {
		t.Fatalf("continuation worker request on brief miss = (%q, %v), want empty/false", text, ok)
	}
}

func TestRequestUsesPersistedOpeningAcrossReentry(t *testing.T) {
	history := []api.Message{
		{ID: "prior", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "edit"},
		{ID: "next", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "edit"},
		{ID: "direction", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Kind: api.MessageKindUserContinuation, Content: "edit"},
		{ID: "hidden", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Visibility: api.MessageVisibilityInternal, Content: "edit"},
		{ID: "boundary", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Kind: api.MessageKindWorkflowBoundary, Content: "edit"},
	}
	workerHistory := []api.Message{
		{ID: "round-a", WorkerID: "a", Kind: api.MessageKindWorkerAssignment, Origin: api.MessageOriginUser, Role: api.MessageRoleUser, Content: "review"},
		{ID: "round-b", WorkerID: "b", Kind: api.MessageKindWorkerAssignment, Origin: api.MessageOriginUser, Role: api.MessageRoleUser, Content: "review"},
	}
	for _, tc := range []struct {
		name     string
		in       promptinput.Input
		history  []api.Message
		id, want string
	}{
		{"host continuation", promptinput.Input{HostSignal: &promptinput.HostSignal{}}, history, "wake", "direction"},
		{"explicit replay", promptinput.Input{Text: "edit"}, history, "prior", "prior"},
		{"unbound direct input", promptinput.Input{Text: "edit"}, history, "", ""},
		{"explicit continuation", promptinput.Input{Text: "edit", Continuation: true, SubmissionIDs: []string{"direction", "another"}}, history, "", "direction"},
		{"recovery", promptinput.Input{Continuation: true, Recovery: &api.PromptRecovery{Action: "retry"}}, history, "", "next"},
		{"worker retry", promptinput.Input{WorkerJobID: "a"}, workerHistory, "", "round-a"},
		{"worker host wake", promptinput.Input{WorkerJobID: "b", HostSignal: &promptinput.HostSignal{}}, workerHistory, "wake", "round-b"},
		{"missing assignment", promptinput.Input{WorkerJobID: "missing"}, workerHistory, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, state := range []Turns{nil, requestReceipts{err: errors.New("read failed")}, requestReceipts{rows: []store.TurnLoadReceipt{{Trigger: store.TurnLoadTriggerTurn, OpeningMessageID: tc.want, Abstained: true}}}} {
				s := &Service{turnStore: state}
				opening, _, decide := s.Request(t.Context(), tc.in, tc.history, tc.id, workflowfacts.ResolvedWorkflowRequest{})
				if opening != tc.want || decide != (tc.want == "" && tc.in.Text != "") {
					t.Fatalf("opening=%q decide=%v", opening, decide)
				}
			}
			fresh := &Service{turnStore: requestReceipts{}}
			opening, _, decide := fresh.Request(t.Context(), tc.in, tc.history, tc.id, workflowfacts.ResolvedWorkflowRequest{})
			if opening != tc.want || decide != (tc.want != "" || tc.in.Text != "") {
				t.Fatalf("unrecorded opening=%q decide=%v", opening, decide)
			}
		})
	}
}

func TestRecoveryTurnsWithTextReuseOriginalOpeningAndDecision(t *testing.T) {
	const (
		origOpening = "opening-1"
		origText    = "Refactor the router to validate headers"
	)
	history := []api.Message{
		{ID: origOpening, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: origText},
		{ID: "asst-partial", Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel, Content: "partial output"},
	}

	for _, action := range []string{"continue", "retry"} {
		t.Run("recovery_"+action, func(t *testing.T) {
			in := promptinput.Input{
				TurnKind:     turnkind.User,
				Text:         "Keep going",
				Continuation: true,
				Recovery:     &api.PromptRecovery{Action: action},
			}
			// Request must resolve to the original opening and text, not "Keep going".
			fresh := &Service{turnStore: requestReceipts{}}
			opening, text, decide := fresh.Request(t.Context(), in, history, "recovery-msg", workflowfacts.ResolvedWorkflowRequest{})
			if opening != origOpening || text != origText || !decide {
				t.Fatalf("fresh Request(%s) = (opening=%q, text=%q, decide=%v), want (%q, %q, true)",
					action, opening, text, decide, origOpening, origText)
			}

			// With a saved turn decision on the original opening, Request and Begin must reuse it.
			recorded := &decisionReceiptStore{
				receipts: []store.TurnLoadReceipt{{
					SessionID:        "session",
					Trigger:          store.TurnLoadTriggerTurn,
					OpeningMessageID: origOpening,
				}},
			}
			fakeDecider := &decidetest.Fake{}
			svc := &Service{
				sessionStore: recorded,
				turnStore:    recorded,
				Ledger:       turnload.NewLedger(),
				decider:      fakeDecider,
				implement: func(context.Context, *api.Session) surface.ImplementSessionState {
					return surface.ImplementSessionState{}
				},
			}
			opening, text, decide = svc.Request(t.Context(), in, history, "recovery-msg", workflowfacts.ResolvedWorkflowRequest{})
			if opening != origOpening || text != origText || decide {
				t.Fatalf("decided Request(%s) = (opening=%q, text=%q, decide=%v), want (%q, %q, false)",
					action, opening, text, decide, origOpening, origText)
			}
			sess := &api.Session{ID: "session"}
			got, err := svc.Begin(t.Context(), sess, in, history, history, "implement", "coordinator", "recovery-msg")
			testutil.FailErr(t, "resume turn", err)
			if got != nil {
				t.Fatalf("Begin(%s) returned new decision %+v instead of reusing saved decision", action, got.opening)
			}
		})
	}

	t.Run("recovery_falls_back_when_no_opening_exists", func(t *testing.T) {
		in := promptinput.Input{
			TurnKind:     turnkind.User,
			Text:         "Keep going",
			Continuation: true,
			Recovery:     &api.PromptRecovery{Action: "continue"},
		}
		fresh := &Service{turnStore: requestReceipts{}}
		opening, text, decide := fresh.Request(t.Context(), in, nil, "recovery-msg", workflowfacts.ResolvedWorkflowRequest{})
		if opening != "recovery-msg" || text != "Keep going" || !decide {
			t.Fatalf("fallback Request = (opening=%q, text=%q, decide=%v), want (\"recovery-msg\", \"Keep going\", true)",
				opening, text, decide)
		}
	})

	t.Run("user_typed_keep_going_stays_new_instruction", func(t *testing.T) {
		in := promptinput.Input{
			TurnKind: turnkind.User,
			Text:     "Keep going",
		}
		recorded := &decisionReceiptStore{
			receipts: []store.TurnLoadReceipt{{
				SessionID:        "session",
				Trigger:          store.TurnLoadTriggerTurn,
				OpeningMessageID: origOpening,
			}},
		}
		svc := &Service{
			sessionStore: recorded,
			turnStore:    recorded,
			Ledger:       turnload.NewLedger(),
			decider:      &decidetest.Fake{},
			implement: func(context.Context, *api.Session) surface.ImplementSessionState {
				return surface.ImplementSessionState{}
			},
		}
		opening, text, decide := svc.Request(t.Context(), in, history, "user-keep-going", workflowfacts.ResolvedWorkflowRequest{})
		if opening != "user-keep-going" || text != "Keep going" || !decide {
			t.Fatalf("user Request = (opening=%q, text=%q, decide=%v), want (\"user-keep-going\", \"Keep going\", true)",
				opening, text, decide)
		}
		sess := &api.Session{ID: "session"}
		got, err := svc.Begin(t.Context(), sess, in, history, history, "implement", "coordinator", "user-keep-going")
		testutil.FailErr(t, "start new turn", err)
		if got == nil || got.opening.OpeningMessageID != "user-keep-going" || got.state.User != "Keep going" {
			t.Fatalf("user Begin = %+v, want new decision for user-keep-going / \"Keep going\"", got)
		}
	})
}
