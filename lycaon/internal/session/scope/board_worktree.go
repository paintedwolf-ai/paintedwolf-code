package scope

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/pkg/api"
)

// CheckWorktree reports a bound worktree that is not where its binding says.
// The host asks, even when an agent's tool call is what needs to know.
func CheckWorktree(ctx context.Context, gm *git.Manager, b project.Binding) error {
	if err := gm.ValidateWorktree(gitexec.WithHostPurpose(ctx, "session_worktree"), b.Toplevel, b.WorktreePath, b.Branch); err != nil {
		if errors.Is(err, git.ErrWorktreeMismatch) {
			return fmt.Errorf("%w: %w", ErrWorktreeStale, err)
		}
		return err
	}
	return nil
}

// WorktreeState reads a bound worktree's state. A failed read is an error, so
// that it never looks like a worktree with nothing to report.
func WorktreeState(ctx context.Context, gm *git.Manager, b project.Binding) (*api.BoardGitWorktree, error) {
	if err := CheckWorktree(ctx, gm, b); err != nil {
		return nil, err
	}
	ctx = gitexec.WithHostPurpose(ctx, "session_worktree")
	status, err := gm.Status(ctx, b.WorktreePath)
	if err != nil {
		return nil, err
	}
	ahead, behind, err := gm.AheadBehindRefs(ctx, b.WorktreePath, b.BaseBranch, b.Branch)
	if err != nil {
		return nil, err
	}
	return &api.BoardGitWorktree{
		Branch: b.Branch, BaseBranch: b.BaseBranch,
		Dirty: status != nil && status.Dirty, AheadOfBase: ahead, BehindBase: behind,
	}, nil
}

// SessionBinding returns the worktree binding of the chat a session belongs to.
func (m *Service) SessionBinding(ctx context.Context, sessionID string) (project.Binding, bool, error) {
	sess, err := m.store.Get(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return project.Binding{}, false, err
	}
	return m.Binding(ctx, sess)
}

// BoardWorktree returns a SnapshotBuilder.Worktree dependency over
// WorktreeState. A board has no place for a failed read, so it shows none.
func (m *Service) BoardWorktree(gm git.GitManager) func(ctx context.Context, sessionID string) *api.BoardGitWorktree {
	manager, ok := gm.(*git.Manager)
	return func(ctx context.Context, sessionID string) *api.BoardGitWorktree {
		if m == nil || m.store == nil || !ok || manager == nil || strings.TrimSpace(sessionID) == "" {
			return nil
		}
		b, bound, err := m.SessionBinding(ctx, sessionID)
		if err == nil && !bound {
			return nil
		}
		var state *api.BoardGitWorktree
		if err == nil {
			state, err = WorktreeState(ctx, manager, b)
		}
		if err != nil {
			slog.WarnContext(ctx, "session worktree state unavailable", "session_id", sessionID, "err", err)
		}
		return state
	}
}
