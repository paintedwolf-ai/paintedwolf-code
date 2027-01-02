// Package persondecisions takes to the model what a person answered or decided about
// a call whose result is already recorded.
package persondecisions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type Store interface {
	GetMessage(ctx context.Context, sessionID, messageID string) (api.Message, error)
	UndeliveredDecisions(ctx context.Context, sessionID string) ([]store.WaitingDecision, error)
}

type Transcript interface {
	Append(context.Context, string, ...api.Message) error
}

// Answers are the answers to questions of the agent that no message has taken to the model,
// each created when the person gave it.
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

// Take records what waits at the end of the chat, in the order it happened, and
// returns the rows it added, as recorded. It waits until the chat holds its row.
func (m *Service) Take(ctx context.Context, sessionID string) ([]api.Message, error) {
	decisions, err := m.store.UndeliveredDecisions(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var waiting []api.Message
	for _, decision := range decisions {
		if parts := transcript.CheckpointDecisionParts(decision.Decision); len(parts) > 0 {
			waiting = append(waiting, decisionMessage(decision, parts))
		}
	}
	if m.answers != nil {
		answers, err := m.answers.UndeliveredAnswers(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		waiting = append(waiting, answers...)
	}
	slices.SortStableFunc(waiting, func(a, b api.Message) int { return a.CreatedAt.Compare(b.CreatedAt) })
	var taken []api.Message
	for _, message := range waiting {
		message.CreatedAt = time.Now().UTC()
		if taken, err = m.record(ctx, sessionID, taken, message); err != nil {
			return nil, err
		}
	}
	return taken, nil
}

// record adds msg to the chat and to taken, unless the chat already holds it.
func (m *Service) record(ctx context.Context, sessionID string, taken []api.Message, msg api.Message) ([]api.Message, error) {
	if err := m.transcript.Append(ctx, sessionID, msg); errors.Is(err, store.ErrDuplicateMessageID) {
		return taken, nil
	} else if err != nil {
		return nil, err
	}
	row, err := m.store.GetMessage(ctx, sessionID, msg.ID)
	return append(taken, row), err
}

func decisionMessage(waiting store.WaitingDecision, parts []api.MessageContentPart) api.Message {
	content := make([]string, 0, len(parts))
	for _, part := range parts {
		content = append(content, part.Content)
	}
	return api.Message{
		ID:   store.DecisionMessageID(waiting.Decision.CheckpointID),
		Role: api.MessageRoleUser, Kind: api.MessageKindPersonDecision, Content: strings.Join(content, "\n\n"), ContentParts: parts,
		Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		Visibility: api.MessageVisibilityInternal, CreatedAt: waiting.DecidedAt,
	}
}
