package inputs

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/publication"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// AskUserAnswerBody is the resolved ask_user result.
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

// PersistCoordinatorAskAnswer writes the answer to its tool row.
func (m *Cards) PersistCoordinatorAskAnswer(ctx context.Context, sessionID string, ask runstate.CoordinatorAsk) {
	if ask.ToolCallID == "" || ask.State != runstate.CoordinatorAskAnswered {
		return
	}
	body := AskUserAnswerBody{
		Status: "answered", PhaseID: ask.ID, Response: ask.Response, Variable: ask.SecretVariable,
		Choices: append([]string(nil), ask.Choices...), ResponseType: ask.AnswerType,
		Purpose: ask.Purpose, ResolvedBy: ask.ResolvedBy,
	}
	if ask.SecretVariable != "" {
		body.Usage = "Use \"$" + ask.SecretVariable + "\" in supported shell-program secret sinks, or pass the reference token in supported tool arguments; the host resolves it only after policy and approval checks."
	}
	if ask.AnsweredAt != nil {
		body.AnsweredAt = ask.AnsweredAt.UTC().Format(time.RFC3339Nano)
	}
	body.OffMenu = answeredAskOffMenu(ask)
	m.PersistAskUserAnswerForToolCall(ctx, sessionID, ask.ToolCallID, body)
}

func (m *Cards) PersistAskUserAnswerForToolCall(ctx context.Context, sessionID, toolCallID string, body AskUserAnswerBody) {
	if m == nil || (m.SessionStore == nil || m.TranscriptStore == nil) {
		return
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return
	}
	content := string(raw)
	m.changeLatest(ctx, sessionID, func(msg api.Message) bool {
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil || strings.TrimSpace(msg.ToolResult.ToolCallID) != toolCallID {
			return false
		}
		tool := strings.TrimSpace(msg.ToolResult.Tool)
		return tool == "" || tool == "ask_user"
	}, func(msg *api.Message) (bool, error) {
		if msg.Content == content && msg.ToolResult.Content == content && msg.ToolResult.Tool == "ask_user" {
			return false, nil
		}
		result := *msg.ToolResult
		result.Content, result.Tool = content, "ask_user"
		msg.Content, msg.ToolResult = content, &result
		return true, nil
	})
}

// changeLatest changes the newest message that matches. change sees the message
// as the write transaction reads it.
func (m *Cards) changeLatest(ctx context.Context, sessionID string, matches func(api.Message) bool, change func(*api.Message) (bool, error)) {
	msgs, err := m.TranscriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "answered question not shown", "session_id", sessionID, "error", err)
		return
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if !matches(msgs[i]) {
			continue
		}
		stored, changed, err := m.TranscriptStore.ChangeMessage(ctx, sessionID, msgs[i].ID, func(msg *api.Message) (bool, error) {
			if !matches(*msg) {
				return false, nil
			}
			return change(msg)
		})
		if err != nil {
			slog.WarnContext(ctx, "answered question not shown", "session_id", sessionID, "message_id", msgs[i].ID, "error", err)
			return
		}
		if changed {
			m.Transcript.PublishPatch(ctx, sessionID, stored)
		}
		return
	}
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

func (m *Cards) AppendAnnouncement(ctx context.Context, sessionID string, msg *api.Message) {
	if m == nil || (m.SessionStore == nil || m.TranscriptStore == nil) || msg == nil {
		return
	}
	if err := m.Transcript.Append(ctx, sessionID, *msg); err != nil {
		// The stable message id turns the immediate retry into one logical append.
		_ = m.Transcript.Append(ctx, sessionID, *msg)
	}
}
func (m *Cards) StampFeedbackAnswer(ctx context.Context, sessionID, runID, phaseID, answer, answererID string) {
	if m == nil || (m.SessionStore == nil || m.TranscriptStore == nil) || strings.TrimSpace(answer) == "" {
		return
	}
	m.changeLatest(ctx, sessionID, func(msg api.Message) bool {
		return msg.WorkflowFeedback != nil && msg.WorkflowFeedback.PhaseID == phaseID && msg.WorkflowRunID == runID
	}, func(msg *api.Message) (bool, error) {
		if strings.TrimSpace(msg.WorkflowFeedback.Answer) != "" {
			return false, nil
		}
		feedback := *msg.WorkflowFeedback
		feedback.Answer = strings.TrimSpace(answer)
		if id := strings.TrimSpace(answererID); id != "" {
			feedback.ResolvedBy = "user"
			feedback.ResolvedByPersonID = id
		}
		msg.WorkflowFeedback = &feedback
		return true, nil
	})
}

type Cards struct {
	SessionStore    Sessions
	TranscriptStore Transcript
	Transcript      *publication.Messages
}
