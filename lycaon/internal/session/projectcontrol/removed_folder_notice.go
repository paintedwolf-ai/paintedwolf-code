package projectcontrol

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/projectremoval"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
)

const rootDetachedReason = "folder removed"

// Notices saves host notices in chats. A chat that already has the message, or
// that is gone, needs nothing more.
type Notices interface {
	SaveNotice(ctx context.Context, sessionID, messageID string, id anchor.ID, vars map[string]any) error
}

// SetNotices wires the saving of notices.
func (m *Service) SetNotices(notices Notices) { m.notices = notices }

// NoticesOfEndedWork sorts the workers and changes that end with a folder by
// the chat they belong to, and names every other chat of the project too. No
// chat is told when none ended. A stopped turn is recorded in its own chat.
func (m *Service) NoticesOfEndedWork(ctx context.Context, projectID string, ended RootDependents) ([]projectremoval.ChatNotice, error) {
	if len(ended.Workers) == 0 && len(ended.Overlays) == 0 {
		return nil, nil
	}
	sessions, err := m.sessionStore.List(ctx)
	if err != nil {
		return nil, err
	}
	var notices []projectremoval.ChatNotice
	place := map[string]int{}
	for _, sess := range sessions {
		if sess != nil && sess.ProjectID == projectID && !sess.IsWorkerChild() {
			place[sess.ID] = len(notices)
			notices = append(notices, projectremoval.ChatNotice{ChatID: sess.ID})
		}
	}
	// The work of a deleted chat has no chat to go to.
	chatOf := func(sessionID string) (*projectremoval.ChatNotice, bool) {
		at, ok := place[sessiontree.RootID(ctx, m.sessionStore, sessionID)]
		if !ok {
			return nil, false
		}
		return &notices[at], true
	}
	for _, w := range ended.Workers {
		if chat, ok := chatOf(w.SessionID); ok {
			chat.Workers = append(chat.Workers, projectremoval.EndedWorker{Name: m.names.Name(ctx, w.JobID), AgentType: w.AgentType})
		}
	}
	for _, o := range ended.Overlays {
		if chat, ok := chatOf(o.SessionID); ok {
			chat.Changes = append(chat.Changes, projectremoval.EndedChange{Worker: m.names.Name(ctx, o.JobID), MergedFiles: o.MergedFiles})
		}
	}
	return notices, nil
}

// TellChatsOfRemovedFolder saves in each chat once what ended with a folder.
// The message id follows from the operation and the chat, so a repetition adds
// nothing. It starts no turn.
func (m *Service) TellChatsOfRemovedFolder(ctx context.Context, operationID, label string, chats []projectremoval.ChatNotice) error {
	if len(chats) == 0 {
		return nil
	}
	operation, err := uuid.Parse(operationID)
	if err != nil {
		return err
	}
	var errs []error
	for _, chat := range chats {
		messageID := uuid.NewSHA1(operation, []byte(chat.ChatID)).String()
		if err := m.notices.SaveNotice(ctx, chat.ChatID, messageID, anchor.ProjectRootDetachCanceled, removedFolderVars(label, chat)); err != nil {
			errs = append(errs, fmt.Errorf("tell chat %s: %w", chat.ChatID, err))
		}
	}
	return errors.Join(errs...)
}

func removedFolderVars(label string, chat projectremoval.ChatNotice) map[string]any {
	workers := make([]map[string]any, 0, len(chat.Workers))
	for _, w := range chat.Workers {
		workers = append(workers, map[string]any{"worker": w.Name, "agent_type": w.AgentType, "reason": rootDetachedReason})
	}
	overlays := make([]map[string]any, 0, len(chat.Changes))
	for _, o := range chat.Changes {
		overlays = append(overlays, map[string]any{"worker": o.Worker, "files": o.MergedFiles})
	}
	return map[string]any{"label": label, "workers": workers, "overlays": overlays}
}
