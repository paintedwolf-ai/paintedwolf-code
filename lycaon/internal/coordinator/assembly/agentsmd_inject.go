package assembly

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

// AgentsMDPolicyDelivery carries resolved policy messages and the active root.
type AgentsMDPolicyDelivery struct {
	Messages     []api.Message
	ActiveRootID string
}

// agentsMDIndex pins the published index for the turn, so a build that
// finishes mid-turn cannot shift the standing prefix or overlay placement.
func (e *turnContextAssembler) agentsMDIndex(ctx context.Context, sess *api.Session, turn *TurnAssemblyScratch) AgentsMDIndex {
	if e == nil || sess == nil || turn == nil || e.deps.AgentsMD.Index == nil {
		return AgentsMDIndex{}
	}
	if turn.agentsMDIndex == nil {
		index := e.deps.AgentsMD.Index(ctx, sess, !turn.projection)
		turn.agentsMDIndex = &index
	}
	return *turn.agentsMDIndex
}

// agentsMDIndexInject keeps the session index in every standing prompt prefix.
func (e *turnContextAssembler) agentsMDIndexInject(ctx context.Context, sess *api.Session, turn *TurnAssemblyScratch) []api.Message {
	block := e.agentsMDIndex(ctx, sess, turn).Message
	if strings.TrimSpace(block.Content) == "" {
		return nil
	}
	block.ContextPinned = true
	return []api.Message{block}
}

// agentsMDChainInject loads current working guidance for resolved scopes.
func (e *turnContextAssembler) agentsMDChainInject(ctx context.Context, sess *api.Session, history []api.Message, turn *TurnAssemblyScratch) (AgentsMDPolicyDelivery, error) {
	if e == nil || sess == nil || turn == nil || e.deps.AgentsMD.Policies == nil {
		return AgentsMDPolicyDelivery{}, nil
	}
	return e.deps.AgentsMD.Policies(ctx, sess, history)
}

// agentsMDRootInject projects active-root guidance for idle prefix preparation.
func (e *turnContextAssembler) agentsMDRootInject(ctx context.Context, sess *api.Session, turn *TurnAssemblyScratch) AgentsMDPolicyDelivery {
	if e == nil || sess == nil || turn == nil || e.deps.AgentsMD.RootPolicies == nil {
		return AgentsMDPolicyDelivery{}
	}
	return e.deps.AgentsMD.RootPolicies(ctx, sess)
}

// splitPreHistoryAgentsMDPolicies lifts the active root's stable policy blocks
// before history when doing so preserves jurisdiction and nested/overlay order.
// The overlay follows nested policy, so it is lifted only when the index shows
// the active root has none.
func splitPreHistoryAgentsMDPolicies(delivery AgentsMDPolicyDelivery, index AgentsMDIndex) (preHistory, tail []api.Message) {
	activeRootID := delivery.ActiveRootID
	if activeRootID == "" {
		return nil, delivery.Messages
	}
	overlayRel := settingsoverlay.Rel("AGENTS.md")
	for _, msg := range delivery.Messages {
		rootID, path, ok := projectPolicyLocation(msg)
		if ok && rootID == activeRootID && (path == "AGENTS.md" || (path == overlayRel && index.RootOnly)) {
			preHistory = append(preHistory, msg)
			continue
		}
		tail = append(tail, msg)
	}
	return preHistory, tail
}

func projectPolicyLocation(msg api.Message) (string, string, bool) {
	if msg.RequestAssembly.Role != requestframe.ProjectGuidance || msg.Role != api.MessageRoleSystem ||
		msg.Origin != api.MessageOriginProject || msg.Authority.Effective() != api.ContentAuthorityDeveloper ||
		msg.TrustTier.Effective() != api.ContentTrustTierTrusted || len(msg.ContentParts) != 0 ||
		msg.SourceContext == nil || len(msg.SourceContext.Locations) != 1 {
		return "", "", false
	}
	loc := msg.SourceContext.Locations[0]
	if loc.RootID == "" || loc.Path == "" {
		return "", "", false
	}
	return loc.RootID, loc.Path, true
}
