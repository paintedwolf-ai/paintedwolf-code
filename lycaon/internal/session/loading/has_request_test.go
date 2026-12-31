package loading

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/pkg/api"
)

type resolvedWorkflow workflowfacts.ResolvedWorkflowRequest

func (w resolvedWorkflow) ResolvedRequest(context.Context, string) (workflowfacts.ResolvedWorkflowRequest, error) {
	return workflowfacts.ResolvedWorkflowRequest(w), nil
}

type unreadableWorkflow struct{}

func (unreadableWorkflow) ResolvedRequest(context.Context, string) (workflowfacts.ResolvedWorkflowRequest, error) {
	return workflowfacts.ResolvedWorkflowRequest{}, errors.New("database is locked")
}

// A host turn continues a request only when Request could name one, so the
// two agree on every chat that can start work: one a person opened, with words
// or with only a file, a watch's, a workflow's, and a worker's.
func TestHasRequestMatchesTheRequestATurnWouldDecideFor(t *testing.T) {
	coordinator := &api.Session{ID: "chat"}
	instruction := api.Message{ID: "opening", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Map this codebase"}
	wake := promptinput.Input{TurnKind: turnkind.HostSignal, HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake, ID: "loop_wake"}}
	hostNote := api.Message{ID: "note", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "Phase entered"}
	onlyFile := api.Message{ID: "file", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "report.csv", ContentParts: []api.MessageContentPart{{Content: "report.csv", Origin: api.MessageOriginAttachment, TrustTier: api.ContentTrustTierUntrusted}}}
	watchPrompt := api.Message{ID: "watch", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindStandingWatchPrompt, Content: "Check the build"}
	parentStart := api.Message{ID: "parent-start", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, WorkflowRunID: "parent-run", Content: "Workflow started"}
	for _, tc := range []struct {
		name     string
		sess     *api.Session
		history  []api.Message
		resolved workflowfacts.ResolvedWorkflowRequest
		want     bool
	}{
		{name: "empty chat", sess: coordinator},
		{name: "host messages only", sess: coordinator, history: []api.Message{hostNote}},
		{name: "user instruction", sess: coordinator, history: []api.Message{hostNote, instruction}, want: true},
		{name: "resolved workflow request", sess: coordinator, history: []api.Message{hostNote}, resolved: workflowfacts.ResolvedWorkflowRequest{RunID: "run", OpeningMessageID: "start", Text: "Build the requested API"}, want: true},
		// An approved plan's implement child inherits the plan's request; the
		// policy opens it at the parent's start, which carries the parent's run.
		{name: "inherited child request", sess: coordinator, history: []api.Message{parentStart, hostNote}, resolved: workflowfacts.ResolvedWorkflowRequest{RunID: "child-run", OpeningMessageID: parentStart.ID, Text: "Plan the change"}, want: true},
		{name: "inherited request with no opening", sess: coordinator, history: []api.Message{parentStart, hostNote}, resolved: workflowfacts.ResolvedWorkflowRequest{RunID: "child-run", Text: "Plan the change"}},
		{name: "only a file", sess: coordinator, history: []api.Message{hostNote, onlyFile}, want: true},
		{name: "a file after an instruction", sess: coordinator, history: []api.Message{instruction, onlyFile}, want: true},
		{name: "standing watch", sess: coordinator, history: []api.Message{hostNote, watchPrompt}, want: true},
		{name: "worker leg", sess: &api.Session{ID: "child", ParentSessionID: "chat"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{workflows: resolvedWorkflow(tc.resolved), turnStore: requestReceipts{}}
			if got := s.HasRequest(t.Context(), tc.sess, tc.history); got != tc.want {
				t.Fatalf("HasRequest = %v, want %v", got, tc.want)
			}
			if tc.sess.IsWorkerChild() {
				return
			}
			resolved, err := s.ResolvedRequest(t.Context(), tc.sess)
			if err != nil {
				t.Fatalf("resolve request: %v", err)
			}
			opening, text, decides := s.Request(t.Context(), wake, tc.history, "", resolved)
			if (opening != "") != tc.want {
				t.Fatalf("Request opens at %q, HasRequest = %v", opening, tc.want)
			}
			if decides != (opening != "" && text != "") {
				t.Fatalf("Request decides = %v at %q for the text %q", decides, opening, text)
			}
		})
	}
}

// A request the store cannot read is not a missing request: the wake stays
// actionable instead of being dropped.
func TestAnUnreadableRequestKeepsAHostTurnActionable(t *testing.T) {
	s := &Service{workflows: unreadableWorkflow{}, turnStore: requestReceipts{}}
	hostNote := api.Message{ID: "note", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "Phase entered"}
	if !s.HasRequest(t.Context(), &api.Session{ID: "chat"}, []api.Message{hostNote}) {
		t.Fatal("an unreadable request dropped the wake")
	}
	if _, err := s.ResolvedRequest(t.Context(), &api.Session{ID: "chat"}); err == nil {
		t.Fatal("the store failure did not reach the caller")
	}
}
