package projectcontrol

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/pkg/api"
)

const rootDetachedReason = "folder removed"

// Notices saves host notices in chats. A chat that already has the message, or
// that is gone, needs nothing more.
type Notices interface {
	SaveNotice(ctx context.Context, sessionID, messageID string, id anchor.ID, vars map[string]any) error
}

// SetNotices wires the saving of notices.
func (m *Service) SetNotices(notices Notices) { m.notices = notices }

// SetFolderLists wires whether the prompt of a chat shows its project's folders
// on each turn. Unwired, every prompt counts as one that does.
func (m *Service) SetFolderLists(lists func(context.Context, *api.Session) (bool, error)) {
	m.listsFolders = lists
}

// ChatsToTell names every chat of the project, with the workers and changes of
// its own that end with a folder. A stopped turn is recorded in its own chat.
func (m *Service) ChatsToTell(ctx context.Context, projectID string, ended RootDependents) ([]projectremoval.ChatNotice, error) {
	sessions, err := m.sessionStore.List(ctx)
	if err != nil {
		return nil, err
	}
	var notices []projectremoval.ChatNotice
	place, chats := map[string]int{}, map[string]string{}
	for _, sess := range sessions {
		if sess != nil {
			chats[sess.ID] = sessiontree.Root(sess)
		}
		if sess != nil && sess.ProjectID == projectID && !sess.IsWorkerChild() {
			place[sess.ID] = len(notices)
			notices = append(notices, projectremoval.ChatNotice{ChatID: sess.ID, RootID: sess.WorkspaceRootID})
		}
	}
	// The work of a deleted chat has no chat to go to.
	chatOf := func(sessionID string) (*projectremoval.ChatNotice, bool) {
		at, ok := place[chats[sessionID]]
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

// TellChatOfRemovedFolder saves in the chat once what the removal of a folder
// did: that work ended, if any did, and that the folders changed, if the prompt
// of the chat does not show them. The message ids follow from the operation and
// the chat, so a repetition adds nothing. It starts no turn.
func (m *Service) TellChatOfRemovedFolder(ctx context.Context, projectID, operationID string, owed projectremoval.FollowUp, chat projectremoval.ChatNotice) error {
	operation, err := uuid.Parse(operationID)
	if err != nil {
		return err
	}
	if owed.WorkEnded {
		id := uuid.NewSHA1(operation, []byte(chat.ChatID)).String()
		if err := m.notices.SaveNotice(ctx, chat.ChatID, id, anchor.ProjectRootDetachCanceled, removedFolderVars(owed.Label, chat)); err != nil {
			return fmt.Errorf("tell of the ended work: %w", err)
		}
	}
	sess, err := m.sessionStore.Get(ctx, chat.ChatID)
	if errors.Is(err, store.ErrSessionNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if m.promptListsFolders(ctx, sess) {
		return nil
	}
	after, err := m.projectRoots(ctx, projectID)
	if errors.Is(err, project.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	before := owed.Roots()
	data, visible := folderChange(sess, projectroot.DiffRoots(before, after), before, after, chat.RootID)
	if !visible {
		return nil
	}
	id := uuid.NewSHA1(operation, []byte(chat.ChatID+"/folders")).String()
	if err := m.notices.SaveNotice(ctx, chat.ChatID, id, anchor.ProjectRootsChanged, data); err != nil {
		return fmt.Errorf("tell of the folders: %w", err)
	}
	return nil
}

// promptListsFolders reports whether the chat reads its folders on each turn. If
// that cannot be told, the chat gets them in a saved notice.
func (m *Service) promptListsFolders(ctx context.Context, sess *api.Session) bool {
	if m.listsFolders == nil || sess.IsWorkerChild() {
		return true
	}
	lists, err := m.listsFolders(ctx, sess)
	if err != nil {
		slog.WarnContext(ctx, "read whether a prompt shows the folders", "session_id", sess.ID, "error", err)
	}
	return err == nil && lists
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
