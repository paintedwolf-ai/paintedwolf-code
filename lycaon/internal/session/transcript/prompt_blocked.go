package transcript

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// PreserveAcceptedPrompt retains user input when execution stops before
// appending a turn, and runs settle in the same database transaction when
// non-nil. It does not resolve feedback or advance workflow state.
func (m *Service) PreserveAcceptedPrompt(ctx context.Context, sessionID string, in promptinput.Input, settle func(*sql.Tx) error) error {
	if in.IsHostTurn() || (strings.TrimSpace(in.SubmissionID) == "" && len(in.SubmissionIDs) == 0) {
		return nil
	}
	author, err := m.PromptAuthor(ctx, in)
	if err != nil {
		return err
	}
	if settle == nil {
		return m.retainPrompt(ctx, sessionID, acceptedPrompt(in, author))
	}
	if err := m.AppendWith(ctx, sessionID, settle, acceptedPrompt(in, author)); err != nil && !errors.Is(err, store.ErrDuplicateMessageID) {
		return fmt.Errorf("retain accepted prompt: %w", err)
	}
	return nil
}

// PreserveStoppedPrompt stores what is left of a stopped message in its place:
// the text of inputs, and notice where a part of it cannot be read. messageID is
// the message the prompt was sent as; if the chat has it, nothing is missing.
func (m *Service) PreserveStoppedPrompt(ctx context.Context, sessionID, messageID string, inputs []promptinput.Input, notice *api.Message) error {
	var rows []api.Message
	if len(inputs) > 0 {
		in := inputs[0]
		if len(inputs) > 1 {
			in = promptinput.Coalesce(inputs)
		}
		author, err := m.PromptAuthor(ctx, in)
		if err != nil {
			return err
		}
		msg := acceptedPrompt(in, author)
		if msg.Content != "" || len(msg.ContentParts) > 0 || len(msg.ArtifactIDs) > 0 {
			rows = append(rows, msg)
		}
	}
	if notice != nil {
		row := *notice
		row.ID, row.CreatedAt = uuid.NewString(), time.Now().UTC()
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	rows[0].ID = messageID
	return m.retainPrompt(ctx, sessionID, rows...)
}

func acceptedPrompt(in promptinput.Input, author string) api.Message {
	msg := api.Message{
		ID: MessageID(in), Role: api.MessageRoleUser,
		Content:       strings.TrimSpace(in.Text),
		ContentParts:  append([]api.MessageContentPart(nil), in.ContentParts...),
		SourceContext: in.SourceContext,
		ArtifactIDs:   append([]string(nil), in.ArtifactIDs...),
		Origin:        api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		AuthorPersonID: author, TrustTier: api.ContentTrustTierTrusted,
		CreatedAt: time.Now().UTC(),
	}
	if in.Continuation {
		msg.Kind = api.MessageKindUserContinuation
	}
	if in.WorkerAssignment {
		msg.Kind = api.MessageKindWorkerAssignment
	}
	StampUserVisibility(&msg)
	return msg
}

func (m *Service) retainPrompt(ctx context.Context, sessionID string, rows ...api.Message) error {
	if err := m.Append(ctx, sessionID, rows...); err != nil && !errors.Is(err, store.ErrDuplicateMessageID) {
		return fmt.Errorf("retain accepted prompt: %w", err)
	}
	return nil
}

// KeepUserMessage records a person's input without resolving feedback or advancing a workflow.
func (m *Service) KeepUserMessage(ctx context.Context, sessionID string, in promptinput.Input) error {
	return m.PreserveAcceptedPrompt(ctx, sessionID, in, nil)
}
