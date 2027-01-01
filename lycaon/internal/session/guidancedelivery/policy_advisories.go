package guidancedelivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) DeliverAdvisories(ctx context.Context, sessionID, anchor string, decision *oar.Decision) error {
	if oar.InlineAdvisory(anchor, decision.Effect) {
		return nil
	}
	return m.queuePolicy(ctx, sessionID, anchor, decision)
}

func (m *Service) queuePolicy(_ context.Context, sessionID, anchor string, decision *oar.Decision) error {
	if decision == nil {
		return nil
	}
	if sessionID == "" {
		return fmt.Errorf("policy advisory delivery requires a session")
	}
	retain := ""
	if anchor == oar.AnchorCoordinatorPostTurn && decision.Effect == oarcore.EffectNudge {
		retain = api.PolicyFeedbackRetainNextTurn
	}
	m.kicks.QueuePolicyFeedback(sessionID, []guidance.PolicyFeedback{{
		Anchor: anchor, Rule: decision.Rule, Effect: string(decision.Effect), Retain: retain, Copy: decision.Copy, PolicyCode: decision.Code,
		ToolFeedback: api.ToolFeedback{Code: decision.Code.String(), Details: decision.Data, Subject: policyfeedback.Subject(sessionID, decision.Data)},
	}})
	return nil
}

// TakePolicy persists before acknowledging. A retry reuses the staged
// message ID, and the loop receives the same screened bytes as durable history.
func (m *Service) TakePolicy(ctx context.Context, sessionID string) ([]api.Message, error) {
	return m.storePolicy(ctx, sessionID, m.kicks.LeasePolicyFeedback(sessionID))
}

// TakeTurnPolicy is TakePolicy for the feedback on a turn that ended with an
// answer. Its message is named after the answer, so a turn that is finished
// again after a restart does not say it twice.
func (m *Service) TakeTurnPolicy(ctx context.Context, sessionID, answerID string) ([]api.Message, error) {
	lease := m.kicks.LeasePolicyFeedback(sessionID)
	if answerID != "" {
		lease.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("turn-feedback/"+answerID)).String()
	}
	return m.storePolicy(ctx, sessionID, lease)
}

func (m *Service) storePolicy(ctx context.Context, sessionID string, lease kick.PolicyFeedbackLease) ([]api.Message, error) {
	if len(lease.Entries) == 0 {
		return nil, nil
	}
	msg, err := m.policyMessage(ctx, lease)
	if err != nil {
		return nil, err
	}
	if err := m.transcript.Append(ctx, sessionID, msg); err != nil && !errors.Is(err, store.ErrDuplicateMessageID) {
		return nil, err
	}
	stored, err := m.transcriptStore.GetMessage(ctx, sessionID, msg.ID)
	if err != nil {
		return nil, err
	}
	if stored.ID == "" {
		return nil, fmt.Errorf("persisted policy feedback %s unavailable", msg.ID)
	}
	m.kicks.AckPolicyFeedback(sessionID, lease.Sequence)
	return []api.Message{stored}, nil
}

func (m *Service) policyMessage(ctx context.Context, lease kick.PolicyFeedbackLease) (api.Message, error) {
	var parts []api.MessageContentPart
	var guidanceText []string
	for _, entry := range lease.Entries {
		if m.renderer == nil {
			return api.Message{}, fmt.Errorf("policy feedback renderer unavailable")
		}
		rendered, err := m.renderer.Render(ctx, oar.StageFromAnchor(entry.Anchor), &oar.Decision{
			Effect: oarcore.Effect(entry.Effect), Code: entry.PolicyCode, Rule: entry.Rule, Copy: entry.Copy, Data: entry.Details,
		})
		if err != nil {
			return api.Message{}, err
		}
		if len(rendered) != 1 {
			return api.Message{}, fmt.Errorf("policy feedback %s rendered %d entries", entry.Rule, len(rendered))
		}
		text := rendered[0].Text
		raw, err := json.Marshal(entry)
		if err != nil {
			return api.Message{}, fmt.Errorf("encode policy feedback: %w", err)
		}
		parts = append(parts,
			api.MessageContentPart{Content: text, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourcePolicyGuidance},
			api.MessageContentPart{Content: string(raw), Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourcePolicyFeedback},
		)
		guidanceText = append(guidanceText, text)
	}
	return api.Message{
		ID: lease.ID, Role: api.MessageRoleUser, Content: strings.Join(guidanceText, "\n\n"), ContentParts: parts,
		Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		Kind: api.MessageKindCoordinatorGuidance, HostSignalID: api.HostSignalPolicyFeedback,
		Visibility: api.MessageVisibilityInternal, CreatedAt: time.Now().UTC(),
	}, nil
}
