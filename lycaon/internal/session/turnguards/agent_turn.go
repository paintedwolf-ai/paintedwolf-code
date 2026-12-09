package turnguards

import (
	"context"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// Provisional checks cannot substitute for the completed-turn gate.
func (m *Service) AfterTurn(ctx context.Context, sess *api.Session, content string, workersIdle bool) (*guidance.Refusal, bool) {
	if m.ToolPolicy.Pipeline == nil || !m.ToolPolicy.Pipeline.AnchorEnforced(oar.AnchorCoordinatorPostTurn) {
		return nil, false
	}
	gc := oar.NewGuardContext()
	m.ToolPolicy.FillSessionFacts(ctx, gc, sess, "", nil)
	m.ToolPolicy.RegisterReproducedSource(ctx, gc, sess, content)
	gc.Session.LastAssistant = content
	gc.Workers.WorkersIdle = workersIdle
	gc.SetContentSegments([]oar.ContentSegment{{Content: content, Role: "assistant", Origin: "model", Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Source: "agent_turn"}})
	res, err := m.ToolPolicy.Pipeline.EvaluateBlock(ctx, oar.AnchorCoordinatorPostTurn, gc)
	if err != nil {
		return guidance.NewRefusal(policycode.Code{}, err.Error()), true
	}
	reject, blocked, err := m.Feedback.RenderResult(ctx, oar.AnchorCoordinatorPostTurn, res)
	if err != nil {
		return guidance.NewRefusal(policycode.Code{}, err.Error()), true
	}
	return reject, blocked
}
