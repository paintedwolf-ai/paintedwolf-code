package assembly

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/pkg/api"
)

type deliverySpy struct {
	called bool
	got    []inject.SiblingNote
	notes  []inject.SiblingNote
}

func (s *deliverySpy) PrepareSiblingNotes(context.Context, string, int) (inject.SiblingNotePage, error) {
	return inject.SiblingNotePage{Notes: s.notes, Cursor: int64(len(s.notes))}, nil
}
func (s *deliverySpy) CommitSiblingNotes(_ context.Context, _, _ string, _ int64, notes []inject.SiblingNote) error {
	s.called = true
	s.got = notes
	return nil
}

func TestWorkerLegInjectRecordsDeliveredSiblingNotes(t *testing.T) {
	root := testpath.ModuleRoot()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	inj := prompts.NewInjectRenderer(pe)

	notes := []inject.SiblingNote{{ID: 11, HasBody: true, Agent: "job-2", Summary: "peer note", Ref: "AGENTS.md:1"}}
	spy := &deliverySpy{notes: notes}
	boardEng := NewBoardEngine(placementStubBoardBuilder{hash: "worker-board"}, nil, nil)
	boardEng.SetInjectRenderer(inj)

	deps := AssemblyDeps{
		Prompts: pe,
		Injects: inj,
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		Workers:    Workers{Leg: placementWorkerCtx{leg: inject.WorkerLegContext{LegID: "leg-1", Checklist: []string{"step"}}}},
		Deliveries: Deliveries{SiblingNotes: spy},
		Board:      boardEng,
	}
	sess := &api.Session{
		ID: "delivery-worker", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "implementer", WorkspacePath: t.TempDir(),
	}

	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(deps))
	eng.BeginPromptTurn(sess.ID, "")
	if _, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{
		{Role: api.MessageRoleUser, Content: "continue"},
	}, nil); err != nil {
		t.Fatalf("BuildCompletionMessages: %v", err)
	}

	for _, reset := range []bool{false, true} {
		if reset {
			eng.BeginPromptTurn(sess.ID, "")
		}
		messages, err := eng.BuildCompletionMessages(t.Context(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "continue"}}, nil)
		if err != nil {
			t.Fatalf("rebuild request: %v", err)
		}
		found := false
		for _, message := range messages {
			for _, part := range message.ContentParts {
				if part.Source == "sibling_notes" {
					found = strings.Contains(part.Content, "finding 11") && strings.Contains(part.Content, "peer note")
					if part.Authority != api.ContentAuthorityNone || part.TrustTier != api.ContentTrustTierUntrusted {
						t.Fatal("peer content promoted to authority")
					}
				}
			}
		}
		if !found {
			t.Fatal("request lost retained finding identity or content")
		}
	}

	if spy.called {
		t.Fatal("assembly must not acknowledge delivery before a response")
	}
	if err := eng.CommitTurnContext(context.Background(), sess.ID, "response-1", nil); err != nil {
		t.Fatalf("commit worker context: %v", err)
	}
	if !spy.called {
		t.Fatal("Deliveries.SiblingNotes.CommitSiblingNotes was not called for the worker leg")
	}
	if len(spy.got) != 1 || spy.got[0].Agent != "job-2" || spy.got[0].Ref != "AGENTS.md:1" {
		t.Fatalf("delivered notes = %+v want the single peer note", spy.got)
	}
}

func TestWorkerLegInjectSkipsDeliveryWhenNoNotes(t *testing.T) {
	root := testpath.ModuleRoot()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	inj := prompts.NewInjectRenderer(pe)

	spy := &deliverySpy{}
	boardEng := NewBoardEngine(placementStubBoardBuilder{hash: "worker-board"}, nil, nil)
	boardEng.SetInjectRenderer(inj)

	deps := AssemblyDeps{
		Prompts: pe,
		Injects: inj,
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		Workers:    Workers{Leg: placementWorkerCtx{leg: inject.WorkerLegContext{LegID: "leg-1", Checklist: []string{"step"}}}},
		Deliveries: Deliveries{SiblingNotes: spy},
		Board:      boardEng,
	}
	sess := &api.Session{
		ID: "delivery-worker-none", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: orchestration.ProfileImplementer, WorkspacePath: t.TempDir(),
	}

	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(deps))
	eng.BeginPromptTurn(sess.ID, "")
	if _, err := eng.BuildCompletionMessages(context.Background(), sess, []api.Message{
		{Role: api.MessageRoleUser, Content: "continue"},
	}, nil); err != nil {
		t.Fatalf("BuildCompletionMessages: %v", err)
	}
	if spy.called {
		t.Fatal("CommitSiblingNotes must not fire when no sibling notes were delivered")
	}
}

func TestWorkerGuidanceAppearsOnceOnStartAndResume(t *testing.T) {
	root := testpath.ModuleRoot()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	policy := api.Message{Role: api.MessageRoleSystem, Content: "Project policy sentinel: use the managed task runner.", Origin: api.MessageOriginProject, Authority: api.ContentAuthorityDeveloper, TrustTier: api.ContentTrustTierTrusted}
	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(AssemblyDeps{Prompts: pe, Injects: prompts.NewInjectRenderer(pe), Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
		return settings.DefaultSessionLimits(), nil
	},
		AgentsMD: AgentsMD{Policies: func(context.Context, *api.Session, []api.Message) (AgentsMDPolicyDelivery, error) {
			return AgentsMDPolicyDelivery{Messages: []api.Message{policy}}, nil
		}},
		Workers: Workers{Leg: placementWorkerCtx{leg: inject.WorkerLegContext{LegID: "leg", AgentsMDMessages: []api.Message{policy}}}},
	}))
	sess := &api.Session{ID: "policy-worker", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild, AgentType: "implementer", WorkspacePath: t.TempDir()}
	for _, resume := range []bool{false, false, true} {
		if resume {
			eng.BeginPromptTurn(sess.ID, "")
		}
		msgs, err := eng.BuildCompletionMessages(t.Context(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "continue"}}, nil)
		if err != nil {
			t.Fatalf("build worker prompt: %v", err)
		}
		count := 0
		for _, msg := range msgs {
			count += strings.Count(msg.Content, policy.Content)
		}
		if count != 1 {
			t.Fatalf("resume=%v policy copies=%d", resume, count)
		}
	}
}

type messageDeliverySpy struct {
	delivery  MessageDelivery
	committed [][]PendingMessageRead
}

func (s *messageDeliverySpy) PrepareMessages(context.Context, *api.Session) (MessageDelivery, error) {
	if len(s.committed) > 0 {
		return MessageDelivery{}, nil
	}
	return s.delivery, nil
}

func (s *messageDeliverySpy) CommitMessages(_ context.Context, _, _ string, pending []PendingMessageRead) error {
	s.committed = append(s.committed, pending)
	return nil
}

func (s *messageDeliverySpy) RoundFrame(context.Context, *api.Session) (WorkerRoundDelivery, bool, error) {
	return WorkerRoundDelivery{}, false, nil
}

func TestWorkerMessagesFailedRenderReplaysOnNextGoodResponse(t *testing.T) {
	root := testpath.ModuleRoot()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	inj := prompts.NewInjectRenderer(pe)

	spy := &messageDeliverySpy{
		delivery: MessageDelivery{
			Recipient: inject.RecipientCoordinator,
			Lines:     []inject.WorkerMessageLine{{Worker: "parser", Seq: 1, Body: "must not be dropped"}},
			Pending:   []PendingMessageRead{{WorkerID: "w-1", Seq: 1, Recipient: inject.RecipientCoordinator}},
		},
	}
	sess := &api.Session{
		ID: "coord-msg-replay", ProjectID: testdbseed.DefaultProjectID,
		AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild, WorkspacePath: t.TempDir(),
	}

	// First attempt: nil Injects makes the worker-messages header fail to render.
	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(AssemblyDeps{
		Prompts: pe,
		Injects: nil,
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		Deliveries: Deliveries{Messages: spy},
	}))
	eng.BeginPromptTurn(sess.ID, "")
	if _, err := eng.BuildCompletionMessages(t.Context(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "go"}}, nil); err == nil {
		t.Fatal("BuildCompletionMessages succeeded despite failed worker-messages header render")
	}
	// Even if a good response commits the turn, the unshown page must not be committed.
	if err := eng.CommitTurnContext(t.Context(), sess.ID, "resp-1", nil); err != nil {
		t.Fatalf("CommitTurnContext after failed render: %v", err)
	}
	if len(spy.committed) != 0 {
		t.Fatalf("failed render committed %d pages, want 0", len(spy.committed))
	}

	// Next request with working Injects delivers the exact same message, then commits it.
	eng.SetDeps(withTestTurnReader(AssemblyDeps{
		Prompts: pe,
		Injects: inj,
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		Deliveries: Deliveries{Messages: spy},
	}))
	eng.BeginPromptTurn(sess.ID, "")
	msgs, err := eng.BuildCompletionMessages(t.Context(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "go"}}, nil)
	if err != nil {
		t.Fatalf("BuildCompletionMessages on retry: %v", err)
	}
	found := false
	for _, m := range msgs {
		for _, part := range m.ContentParts {
			if part.Source == "worker_messages" && strings.Contains(part.Content, "must not be dropped") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("retry request did not deliver the previously unshown worker message")
	}
	if err := eng.CommitTurnContext(t.Context(), sess.ID, "resp-2", msgs); err != nil {
		t.Fatalf("CommitTurnContext on retry: %v", err)
	}
	if len(spy.committed) != 1 || len(spy.committed[0]) != 1 || spy.committed[0][0] != spy.delivery.Pending[0] {
		t.Fatalf("committed = %+v, want the pending message once", spy.committed)
	}
}
