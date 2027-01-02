package transcript

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// Admission receipts retain the original sender.
func (m *Service) PromptAuthor(ctx context.Context, in promptinput.Input) (string, error) {
	if in.AuthorPersonID != "" {
		return in.AuthorPersonID, nil
	}
	author, err := people.Acting(ctx, m.people)
	if err != nil {
		return "", fmt.Errorf("resolve prompt author: %w", err)
	}
	return author.ID, nil
}

func MessageID(in promptinput.Input) string {
	if id := in.SubmissionMessageID(); id != "" {
		return id
	}
	return uuid.NewString()
}

// HoldsContinuation reports whether the chat already holds a submitted prompt
// as direction inside the turn it was sent into.
func (m *Service) HoldsContinuation(ctx context.Context, sessionID string, in promptinput.Input) (bool, error) {
	id := in.SubmissionMessageID()
	if id == "" {
		return false, nil
	}
	stored, err := m.transcriptStore.GetMessage(ctx, sessionID, id)
	if errors.Is(err, store.ErrMessageNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the prompt's message %s: %w", id, err)
	}
	return stored.Kind == api.MessageKindUserContinuation, nil
}

// AppendContinuation records direction inside the open visible turn. With
// settle, the message and what settle writes are stored together or not at all.
func (m *Service) AppendContinuation(ctx context.Context, sessionID string, in promptinput.Input, settle func(*sql.Tx) error) (api.Message, error) {
	msg := api.Message{
		ID: MessageID(in), Role: api.MessageRoleUser,
		ContentParts:  append([]api.MessageContentPart(nil), in.ContentParts...),
		SourceContext: in.SourceContext,
		ArtifactIDs:   append([]string(nil), in.ArtifactIDs...),
		Content:       strings.TrimSpace(in.Text), Kind: api.MessageKindUserContinuation,
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		AuthorPersonID: in.AuthorPersonID,
		TrustTier:      api.ContentTrustTierTrusted, CreatedAt: time.Now().UTC(),
	}
	StampUserVisibility(&msg)
	rows := []api.Message{msg}
	var err error
	if settle == nil {
		err = m.Append(ctx, sessionID, rows...)
	} else {
		err = m.AppendWith(ctx, sessionID, settle, rows...)
	}
	if err == nil {
		msg = rows[0]
	} else if settle != nil || !errors.Is(err, store.ErrDuplicateMessageID) {
		return api.Message{}, err
	} else {
		stored, getErr := m.transcriptStore.GetMessage(ctx, sessionID, msg.ID)
		if getErr != nil {
			return api.Message{}, fmt.Errorf("reload duplicate continuation message %s: %w", msg.ID, getErr)
		}
		if stored.ID == "" {
			return api.Message{}, fmt.Errorf("reload duplicate continuation message %s: %w", msg.ID, sql.ErrNoRows)
		}
		msg = stored
	}
	if m.workflows != nil && !in.IsRecoveryTurn() && api.IsUserInstructionMessage(msg) {
		if err := m.workflows.Feedback.TryResolveUserFeedback(ctx, sessionID, msg.ID, msg.AuthorPersonID, msg.Content); err != nil {
			return api.Message{}, fmt.Errorf("resolve user feedback from continuation: %w", err)
		}
	}
	return msg, nil
}
