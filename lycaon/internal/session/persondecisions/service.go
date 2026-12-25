// Package persondecisions takes to the model what a person answered or decided about
// a call whose result is already recorded.
package persondecisions

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type Store interface {
	GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error)
	LateDecisions(ctx context.Context, sessionID string) ([]api.CheckpointDecisionMeta, error)
	SettleLateDecision(ctx context.Context, sessionID, checkpointID string) error
}

type Transcript interface {
	Append(context.Context, string, ...api.Message) error
}

// Answers are the answers to ask_user that no message has taken to the model.
type Answers interface {
	UndeliveredAnswers(ctx context.Context, sessionID string) ([]api.Message, error)
}

type Service struct {
	store      Store
	transcript Transcript
	answers    Answers
}

func New(store Store, transcript Transcript) *Service {
	return &Service{store: store, transcript: transcript}
}

func (m *Service) SetAnswers(answers Answers) { m.answers = answers }

// Take records each waiting decision at the end of the chat and returns the
// rows as recorded. A decision keeps waiting until its row is.
func (m *Service) Take(ctx context.Context, sessionID string) ([]api.Message, error) {
	late, err := m.store.LateDecisions(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var taken []api.Message
	for _, decision := range late {
		if parts := transcript.CheckpointDecisionParts(decision); len(parts) > 0 {
			row, err := m.record(ctx, sessionID, decisionMessage(decision, parts))
			if err != nil {
				return nil, err
			}
			taken = append(taken, row)
		}
		if err := m.store.SettleLateDecision(ctx, sessionID, decision.CheckpointID); err != nil {
			return nil, err
		}
	}
	if m.answers == nil {
		return taken, nil
	}
	answers, err := m.answers.UndeliveredAnswers(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	for _, answer := range answers {
		row, err := m.record(ctx, sessionID, answer)
		if err != nil {
			return nil, err
		}
		taken = append(taken, row)
	}
	return taken, nil
}

func (m *Service) record(ctx context.Context, sessionID string, msg api.Message) (api.Message, error) {
	if err := m.transcript.Append(ctx, sessionID, msg); err != nil && !errors.Is(err, store.ErrDuplicateMessageID) {
		return api.Message{}, err
	}
	return m.store.GetMessage(ctx, sessionID, msg.ID)
}

func decisionMessage(decision api.CheckpointDecisionMeta, parts []api.MessageContentPart) api.Message {
	content := make([]string, 0, len(parts))
	for _, part := range parts {
		content = append(content, part.Content)
	}
	return api.Message{
		ID:   uuid.NewSHA1(uuid.NameSpaceOID, []byte("late-decision:"+decision.CheckpointID)).String(),
		Role: api.MessageRoleUser, Kind: api.MessageKindPersonDecision, Content: strings.Join(content, "\n\n"), ContentParts: parts,
		Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		Visibility: api.MessageVisibilityInternal, CreatedAt: time.Now().UTC(),
	}
}
