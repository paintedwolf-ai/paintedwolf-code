package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/pkg/api"
)

var errChatFoldersUnread = errors.New("the folders of the chat could not be read")

// ChatFolders tells where the folders of a chat and its project are now.
type ChatFolders struct {
	Projects ProjectStore
	// Sessions returns the folders that a chat uses. Without it only those of
	// the project are known.
	Sessions SessionRootsResolver
	DataDir  string
}

// describe adds to data whether root is the project's own folder or the place
// of the chat's worktree, which a new worktree of the same chat takes again.
func (c ChatFolders) describe(ctx context.Context, projectID, chatID string, root projectroot.RootRef, data map[string]any) {
	if c.Projects == nil || strings.TrimSpace(projectID) == "" {
		return
	}
	p, err := c.Projects.Get(ctx, projectID)
	if err != nil || p == nil {
		slog.WarnContext(ctx, "read the project of a refused folder", "project_id", projectID, "session_id", chatID, "err", err)
		return
	}
	if _, other, _ := workerlane.SameRootSet([]projectroot.RootRef{root}, project.RootRefsFrom(p)); root.ID != "" && other.ID == "" {
		data["project_folder"] = true
		return
	}
	chat := strings.TrimSpace(chatID)
	if chat == "" || strings.TrimSpace(c.DataDir) == "" {
		return
	}
	dir := enginepaths.SessionWorktreeDir(enginepaths.SessionWorktreesRootUnder(c.DataDir), project.PrimaryRootPath(p), chat)
	if projectroot.PathWithinRoot(dir, root.Path) {
		data["chat_worktree"] = true
	}
}

// current returns where the folders of the task's chat are now, or those
// of its project without a chat. They are not known without either. The error is
// errChatFoldersUnread when those of the chat could not be read.
func (c ChatFolders) current(ctx context.Context, task *api.WorkerTask) ([]projectroot.RootRef, bool, error) {
	if task == nil {
		return nil, false, nil
	}
	if chat := strings.TrimSpace(task.ParentSessionID); chat != "" && c.Sessions != nil {
		roots, err := c.Sessions(ctx, chat)
		if err != nil {
			slog.WarnContext(ctx, "read the folders of a chat", "session_id", chat, "err", err)
			return nil, false, errChatFoldersUnread
		}
		return roots, true, nil
	}
	if c.Projects == nil || strings.TrimSpace(task.ProjectID) == "" {
		return nil, false, nil
	}
	p, err := c.Projects.Get(ctx, task.ProjectID)
	if err != nil {
		return nil, false, fmt.Errorf("read the project's folders: %w", err)
	}
	return project.RootRefsFrom(p), true, nil
}

// folderRefusal is why a result cannot land in a folder. Without data it can.
type folderRefusal struct {
	code policycode.Code
	data map[string]any
}

// refuse names root, and where it belongs, in the refusal of a result of task.
func (c ChatFolders) refuse(ctx context.Context, task *api.WorkerTask, code policycode.Code, root projectroot.RootRef, data map[string]any) folderRefusal {
	data["path"], data["root_label"] = filepath.Clean(root.Path), workerlane.RootLabel(root)
	c.describe(ctx, task.ProjectID, task.ParentSessionID, root, data)
	return folderRefusal{code: code, data: data}
}

// refuseTargets returns why a result of task cannot land in targets, the
// folders it changes. Other folders do not affect the result.
func (c ChatFolders) refuseTargets(ctx context.Context, task *api.WorkerTask, targets []projectroot.RootRef) (folderRefusal, error) {
	if len(targets) == 0 {
		return folderRefusal{}, nil
	}
	if root, err := workerlane.CheckFolders(targets); err != nil {
		status, reason := "inaccessible", err.Error()
		switch {
		case errors.Is(err, os.ErrNotExist):
			status, reason = "missing", ""
		case errors.Is(err, projectroot.ErrInvalidRootSet):
			status, reason = "not a directory", ""
		}
		data := map[string]any{"root_status": status, "reason": reason}
		if current, _, err := c.current(ctx, task); err == nil {
			if _, recorded, now := workerlane.SameRootSet([]projectroot.RootRef{root}, current); recorded.ID != "" {
				data["requested_path"] = now.Path
			} else if root.ID != "" && len(current) > 0 {
				data["chat_uses_folder"] = true
			}
		}
		return c.refuse(ctx, task, policycode.OverlayPromoteTargetUnavailable, root, data), nil
	}
	current, known, err := c.current(ctx, task)
	if errors.Is(err, errChatFoldersUnread) {
		return c.refuse(ctx, task, policycode.OverlayPromoteTargetUnavailable, targets[0], map[string]any{"chat_folders_unread": true}), nil
	}
	if err != nil || !known {
		return folderRefusal{}, err
	}
	if equal, recorded, now := workerlane.SameRootSet(targets, current); !equal && recorded.ID != "" {
		return c.refuse(ctx, task, policycode.OverlayPromoteTargetMismatch, recorded, map[string]any{"requested_path": now.Path}), nil
	}
	return folderRefusal{}, nil
}
