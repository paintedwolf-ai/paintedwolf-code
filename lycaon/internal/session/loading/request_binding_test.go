package loading

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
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

type requestWorker struct{ task *api.WorkerTask }

func (w requestWorker) Get(string) (*api.WorkerTask, bool) { return w.task, w.task != nil }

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
	s := &Service{workerQueue: requestWorker{&api.WorkerTask{ID: "job", ParentSessionID: "parent", ChildSessionID: "child", AgentType: "implementer", Brief: "Original charter", LegID: "leg", Prompt: "Scoped follow-up"}}}
	child := &api.Session{ID: "child", ParentSessionID: "parent", AgentType: "implementer"}
	text, ok := s.WorkerRequest(child, "", "opening", []api.Message{{ID: "opening", WorkerID: "job"}})
	if !ok || text != "Scoped follow-up" {
		t.Fatalf("worker request=%q ok=%v", text, ok)
	}
	child.ParentSessionID = "foreign"
	if _, ok = s.WorkerRequest(child, "job", "", nil); ok {
		t.Fatal("assignment crossed parent session")
	}

	// Continuation jobs leave Prompt empty; WorkerRequest returns the worker's
	// standing brief from its records even when job.Brief holds a work ID or
	// LegID is set.
	child.ParentSessionID = "parent"
	cont := &Service{workerQueue: requestWorker{&api.WorkerTask{
		ID: "job-cont", ParentSessionID: "parent", ChildSessionID: "child",
		AgentType: "implementer", Brief: "work-unit-42", LegID: "leg-1", Prompt: "",
	}}}
	cont.SetWorkerBriefs(func(jobID string) (string, bool) {
		if jobID == "job-cont" {
			return "Implement the parser cleanly", true
		}
		return "", false
	})
	text, ok = cont.WorkerRequest(child, "job-cont", "", nil)
	if !ok || text != "Implement the parser cleanly" {
		t.Fatalf("continuation worker request = (%q, %v), want standing brief", text, ok)
	}
	// If records lookup fails or returns no brief for a continuation job,
	// WorkerRequest returns no request rather than falling back to job.Brief.
	cont.SetWorkerBriefs(func(string) (string, bool) { return "", false })
	if text, ok = cont.WorkerRequest(child, "job-cont", "", nil); ok || text != "" {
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
