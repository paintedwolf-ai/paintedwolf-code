package assembly

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/pkg/api"
)

type peerFixture struct {
	counts   inject.FindingCounts
	refusals []inject.PeerRefusal
}

func (p peerFixture) FindingCounts(context.Context, string) (inject.FindingCounts, error) {
	return p.counts, nil
}

func (p peerFixture) PeerRefusals(context.Context, string) []inject.PeerRefusal { return p.refusals }

// Every request states the finding counts as the host's own words and carries
// what peers were refused only as untrusted peer text.
func TestWorkerRequestSeparatesFindingCountsFromPeerText(t *testing.T) {
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()})
	inj := prompts.NewInjectRenderer(pe)
	boardEng := NewBoardEngine(placementStubBoardBuilder{hash: "worker-board"}, nil, nil)
	boardEng.SetInjectRenderer(inj)
	const refused = "refusal sentinel"
	peers := peerFixture{counts: inject.FindingCounts{Total: 9173, Unread: 4261}, refusals: []inject.PeerRefusal{{Agent: "job-2", Summary: refused, Ref: "a.go:1"}}}
	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(AssemblyDeps{
		Prompts: pe, Injects: inj,
		Limits:  func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		Workers: Workers{Leg: placementWorkerCtx{leg: inject.WorkerLegContext{LegID: "leg-1", Checklist: []string{"step"}}}, Peers: peers},
		Board:   boardEng,
	}))
	sess := &api.Session{
		ID: "delivery-worker", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		Posture: api.SessionPostureBuild, AgentType: "implementer", WorkspacePath: t.TempDir(),
	}
	for request := range 3 {
		if request != 1 {
			eng.BeginPromptTurn(sess.ID, "")
		}
		messages, err := eng.BuildCompletionMessages(t.Context(), sess, []api.Message{{Role: api.MessageRoleUser, Content: "continue"}}, nil)
		if err != nil {
			t.Fatalf("assemble request %d: %v", request, err)
		}
		counted, carried := false, false
		for _, message := range messages {
			for _, part := range message.ContentParts {
				trusted := part.TrustTier == api.ContentTrustTierTrusted
				if strings.Contains(part.Content, "9173") && strings.Contains(part.Content, "4261") {
					counted = trusted
				}
				if strings.Contains(part.Content, refused) {
					if trusted || part.Authority != api.ContentAuthorityNone {
						t.Fatalf("peer text has authority: %+v", part)
					}
					carried = true
				}
			}
		}
		if !counted || !carried {
			t.Fatalf("request %d: counts=%v refusals=%v", request, counted, carried)
		}
	}
}

func TestWorkerGuidanceAppearsOnceOnStartAndResume(t *testing.T) {
	root := testpath.ModuleRoot()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	policy := api.Message{Role: api.MessageRoleSystem, Content: "Project policy sentinel: use the managed task runner.", Origin: api.MessageOriginProject, Authority: api.ContentAuthorityDeveloper, TrustTier: api.ContentTrustTierTrusted}
	eng := &AssemblyEngine{}
	eng.SetDeps(withTestTurnReader(AssemblyDeps{Prompts: pe, Injects: prompts.NewInjectRenderer(pe), Limits: func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
		AgentsMD: AgentsMD{Policies: func(context.Context, *api.Session, []api.Message) (AgentsMDPolicyDelivery, error) {
			return AgentsMDPolicyDelivery{Messages: []api.Message{policy}}, nil
		}},
		Workers: Workers{Leg: placementWorkerCtx{leg: inject.WorkerLegContext{LegID: "leg", AgentsMDMessage: policy}}},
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
