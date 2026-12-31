package inputs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/session/store"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// AskUserAnswerBody is what the model reads as a person's answer. Prompt is the
// question of a workflow, which no call of the model holds.
type AskUserAnswerBody struct {
	Status   string   `json:"status"`
	PhaseID  string   `json:"phase_id"`
	Prompt   string   `json:"prompt,omitempty"`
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

// answeredAsks holds each chat's answered asks. The asks in the workflow runs
// are the record; a chat is read from there once, so an answer outlives the
// host that received it. Locking is per chat so a slow read in one chat does
// not delay another.
type answeredAsks struct {
	mu    sync.Mutex
	chats map[string]*chatAnsweredAsks
}

type chatAnsweredAsks struct {
	mu   sync.Mutex
	read bool
	asks []runstate.CoordinatorAsk
}

func (a *answeredAsks) chat(sessionID string) *chatAnsweredAsks {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.chats == nil {
		a.chats = make(map[string]*chatAnsweredAsks)
	}
	entry := a.chats[sessionID]
	if entry == nil {
		entry = &chatAnsweredAsks{}
		a.chats[sessionID] = entry
	}
	return entry
}

func (a *answeredAsks) add(sessionID string, ask runstate.CoordinatorAsk) {
	entry := a.chat(sessionID)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.read && !slices.ContainsFunc(entry.asks, func(known runstate.CoordinatorAsk) bool { return answerMessageID(known) == answerMessageID(ask) }) {
		entry.asks = append(entry.asks, ask)
	}
}

func (a *answeredAsks) forget(sessionID string) {
	a.mu.Lock()
	entry := a.chats[sessionID]
	delete(a.chats, sessionID)
	a.mu.Unlock()
	if entry != nil {
		entry.mu.Lock()
		entry.read = false
		entry.asks = nil
		entry.mu.Unlock()
	}
}

// UndeliveredAnswers returns the message for each answer the model has not
// been given, created when the person answered. An answer stays undelivered
// while the chat holds its question and no message with it.
func (m *Asks) UndeliveredAnswers(ctx context.Context, sessionID string) ([]api.Message, error) {
	entry := m.Cards.answered.chat(sessionID)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if !entry.read {
		asks, err := m.answeredInRuns(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		entry.asks = asks
		entry.read = true
	}
	var messages []api.Message
	for _, ask := range entry.asks {
		waits, err := m.answerWaits(ctx, sessionID, ask)
		if err != nil {
			return nil, err
		}
		if !waits {
			continue
		}
		message, err := answerMessage(ask)
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, nil
}

// answeredInRuns reads the answered asks of the chat's runs, oldest first.
func (m *Asks) answeredInRuns(ctx context.Context, sessionID string) ([]runstate.CoordinatorAsk, error) {
	var asks []runstate.CoordinatorAsk
	cursor := ""
	for {
		page, err := m.Runs.ListPageBySession(ctx, sessionID, 0, nil, cursor)
		if err != nil {
			return nil, fmt.Errorf("list workflow runs for answers: %w", err)
		}
		for _, run := range page.Runs {
			vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
			if err != nil {
				return nil, fmt.Errorf("read answers of workflow run %s: %w", run.ID, err)
			}
			asks = append(asks, runstate.AnsweredAsks(vars)...)
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	slices.SortStableFunc(asks, func(a, b runstate.CoordinatorAsk) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return asks, nil
}

// answerWaits reports whether the chat still holds the question, as the card of
// a workflow or the call of the model, and the model has no answer to it:
// neither in a message of its own nor in a call's result recorded with it.
func (m *Asks) answerWaits(ctx context.Context, sessionID string, ask runstate.CoordinatorAsk) (bool, error) {
	if _, err := m.TranscriptStore.GetMessage(ctx, sessionID, answerMessageID(ask)); err == nil {
		return false, nil
	} else if !errors.Is(err, store.ErrMessageNotFound) {
		return false, err
	}
	if ask.ToolCallID == "" {
		cardID := ask.CardMessageID
		if cardID == "" {
			cardID = runstate.AnnouncementMessageID(ask.RunID, ask.ID)
		}
		_, err := m.TranscriptStore.GetMessage(ctx, sessionID, cardID)
		if errors.Is(err, store.ErrMessageNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	id, err := m.TranscriptStore.ToolResultMessageID(ctx, sessionID, ask.ToolCallID)
	if errors.Is(err, store.ErrMessageNotFound) {
		return m.TranscriptStore.HoldsToolCall(ctx, sessionID, ask.ToolCallID)
	}
	if err != nil {
		return false, err
	}
	row, err := m.TranscriptStore.GetMessage(ctx, sessionID, id)
	if err != nil {
		return false, err
	}
	var body AskUserAnswerBody
	answered := json.Unmarshal([]byte(row.Content), &body) == nil && body.Status == string(runstate.CoordinatorAskAnswered)
	return !answered, nil
}

func answerMessageID(ask runstate.CoordinatorAsk) string {
	key := "ask-answer:" + ask.RunID + ":" + ask.ID
	if ask.ToolCallID == "" {
		// A phase that is entered again asks again under the same ID.
		key += ":" + ask.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
}

func answerMessage(ask runstate.CoordinatorAsk) (api.Message, error) {
	prompt := ""
	if ask.ToolCallID == "" {
		prompt = ask.Prompt
	}
	body := AskUserAnswerBody{
		Status: string(runstate.CoordinatorAskAnswered), PhaseID: ask.ID, Prompt: prompt, Response: ask.Response, Variable: ask.SecretVariable,
		Choices: append([]string(nil), ask.Choices...), ResponseType: ask.AnswerType,
		Purpose: ask.Purpose, ResolvedBy: ask.ResolvedBy, OffMenu: answeredAskOffMenu(ask),
	}
	if ask.SecretVariable != "" {
		body.Usage = secretcap.Usage(ask.SecretVariable, nil).AnyTool
	}
	answeredAt := ask.CreatedAt
	if ask.AnsweredAt != nil {
		answeredAt = *ask.AnsweredAt
		body.AnsweredAt = answeredAt.UTC().Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return api.Message{}, fmt.Errorf("encode answer: %w", err)
	}
	return api.Message{
		ID: answerMessageID(ask), Role: api.MessageRoleUser, Kind: api.MessageKindPersonDecision, Content: string(raw),
		Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted,
		Visibility: api.MessageVisibilityInternal, CreatedAt: answeredAt.UTC(),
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
