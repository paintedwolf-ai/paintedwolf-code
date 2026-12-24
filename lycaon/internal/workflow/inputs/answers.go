package inputs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/session/store"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// AskUserAnswerBody is what the model reads as the answer to its ask_user call.
type AskUserAnswerBody struct {
	Status   string   `json:"status"`
	PhaseID  string   `json:"phase_id"`
	Response string   `json:"response"`
	Variable string   `json:"variable,omitempty"`
	Usage    string   `json:"usage,omitempty"`
	Choices  []string `json:"choices,omitempty"`
	// OffMenu marks a choice outside the offered options.
	OffMenu      bool                     `json:"off_menu,omitempty"`
	ResponseType api.FeedbackResponseType `json:"response_type,omitempty"`
	Purpose      string                   `json:"purpose,omitempty"`
	ResolvedBy   string                   `json:"resolved_by"`
	AnsweredAt   string                   `json:"answered_at,omitempty"`
}

// answeredAsks holds each chat's answers that no message has taken to the
// model. The asks in the workflow runs are the record; a chat is read from
// there once, so an answer outlives the host that received it.
type answeredAsks struct {
	mu    sync.Mutex
	chats map[string][]runstate.CoordinatorAsk
}

func (a *answeredAsks) add(sessionID string, ask runstate.CoordinatorAsk) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if asks, read := a.chats[sessionID]; read {
		a.chats[sessionID] = append(asks, ask)
	}
}

func (a *answeredAsks) forget(sessionID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.chats, sessionID)
}

// UndeliveredAnswers returns the message for each answer the model has not
// been given. An answer stays undelivered until its message is recorded.
func (m *Asks) UndeliveredAnswers(ctx context.Context, sessionID string) ([]api.Message, error) {
	answers := &m.Cards.answered
	answers.mu.Lock()
	defer answers.mu.Unlock()
	asks, read := answers.chats[sessionID]
	if !read {
		var err error
		if asks, err = m.answeredInRuns(ctx, sessionID); err != nil {
			return nil, err
		}
	}
	waiting := make([]runstate.CoordinatorAsk, 0, len(asks))
	var messages []api.Message
	for _, ask := range asks {
		delivered, err := m.answerDelivered(ctx, sessionID, ask)
		if err != nil {
			return nil, err
		}
		if delivered {
			continue
		}
		message, err := answerMessage(ask)
		if err != nil {
			return nil, err
		}
		waiting = append(waiting, ask)
		messages = append(messages, message)
	}
	if answers.chats == nil {
		answers.chats = make(map[string][]runstate.CoordinatorAsk)
	}
	answers.chats[sessionID] = waiting
	return messages, nil
}

// answeredInRuns reads the newest runs. An open question holds its run, so an
// answer that still waits is in one of them.
func (m *Asks) answeredInRuns(ctx context.Context, sessionID string) ([]runstate.CoordinatorAsk, error) {
	runs, err := m.Runs.ListBySession(ctx, sessionID, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("list workflow runs for answers: %w", err)
	}
	var asks []runstate.CoordinatorAsk
	for i := len(runs) - 1; i >= 0; i-- {
		vars, err := m.Runs.GetScaffoldVars(ctx, runs[i].ID)
		if err != nil {
			return nil, fmt.Errorf("read answer of workflow run %s: %w", runs[i].ID, err)
		}
		ask, ok := runstate.CoordinatorAskFromVars(vars)
		if ok && ask.State == runstate.CoordinatorAskAnswered && ask.ToolCallID != "" {
			asks = append(asks, ask)
		}
	}
	return asks, nil
}

// answerDelivered reports whether the model has the answer: in its own
// message, or in a call's result that was recorded with it.
func (m *Asks) answerDelivered(ctx context.Context, sessionID string, ask runstate.CoordinatorAsk) (bool, error) {
	if _, err := m.TranscriptStore.GetMessage(ctx, sessionID, answerMessageID(ask)); err == nil {
		return true, nil
	} else if !errors.Is(err, store.ErrMessageNotFound) {
		return false, err
	}
	id, err := m.TranscriptStore.ToolResultMessageID(ctx, sessionID, ask.ToolCallID)
	if errors.Is(err, store.ErrMessageNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	row, err := m.TranscriptStore.GetMessage(ctx, sessionID, id)
	if err != nil {
		return false, err
	}
	var body AskUserAnswerBody
	return json.Unmarshal([]byte(row.Content), &body) == nil && body.Status == string(runstate.CoordinatorAskAnswered), nil
}

func answerMessageID(ask runstate.CoordinatorAsk) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("ask-answer:"+ask.RunID+":"+ask.ID)).String()
}

func answerMessage(ask runstate.CoordinatorAsk) (api.Message, error) {
	body := AskUserAnswerBody{
		Status: string(runstate.CoordinatorAskAnswered), PhaseID: ask.ID, Response: ask.Response, Variable: ask.SecretVariable,
		Choices: append([]string(nil), ask.Choices...), ResponseType: ask.AnswerType,
		Purpose: ask.Purpose, ResolvedBy: ask.ResolvedBy, OffMenu: answeredAskOffMenu(ask),
	}
	if ask.SecretVariable != "" {
		body.Usage = "Use \"$" + ask.SecretVariable + "\" in supported shell-program secret sinks, or pass the reference token in supported tool arguments; the host resolves it only after policy and approval checks."
	}
	if ask.AnsweredAt != nil {
		body.AnsweredAt = ask.AnsweredAt.UTC().Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return api.Message{}, fmt.Errorf("encode answer: %w", err)
	}
	return api.Message{
		ID: answerMessageID(ask), Role: api.MessageRoleUser, Kind: api.MessageKindPersonDecision, Content: string(raw),
		Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		Visibility: api.MessageVisibilityInternal, CreatedAt: time.Now().UTC(),
	}, nil
}

func answeredAskOffMenu(ask runstate.CoordinatorAsk) bool {
	if len(ask.Options) == 0 {
		return false
	}
	for _, choice := range ask.Choices {
		if !workflowdef.OptionDeclared(ask.Options, choice) {
			return true
		}
	}
	return false
}
