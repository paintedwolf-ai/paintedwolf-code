package chats

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/session/store"
)

// RetireForProjectDelete deletes every project chat, including worktree-bound ones.
func (m *Service) RetireForProjectDelete(ctx context.Context, projectID string, progress func(int, int)) error {
	if m == nil || (m.sessionStore == nil) {
		return fmt.Errorf("session manager not configured")
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return fmt.Errorf("project_id required")
	}
	ctx = bgprocess.WithTerminationReason(ctx, bgprocess.TerminationProjectDeleted)
	plan, err := planProjectRetirement(ctx, m.sessionStore, projectID)
	if err != nil {
		return err
	}
	completed := 0
	report := func() {
		if progress != nil {
			progress(completed, plan.total)
		}
	}
	report()
	for _, root := range plan.roots {
		if err := m.retireSessionForProjectDelete(ctx, root, func() { completed++; report() }); err != nil {
			return err
		}
	}
	return nil
}

// retireSessionForProjectDelete releases one root tree; retired reports each
// chat whose runtime is gone, so a single large tree still shows movement.
func (m *Service) retireSessionForProjectDelete(
	ctx context.Context,
	root retirementRoot,
	retired func(),
) error {
	sess, tree := root.session, root.tree
	lock := m.prompt.Acquire(sess.ID)
	lock.Lock()
	defer lock.Unlock()

	scratchNames, err := m.scratchNames(ctx, tree)
	if err != nil {
		return err
	}
	if m.workers != nil {
		if err := m.workers.AbortAllWorkers(ctx, sess.ID, sess.ProjectID, "project deletion"); err != nil {
			return fmt.Errorf("stop workers of chat %s: %w", sess.ID, err)
		}
	}
	if err := m.disposeTree(ctx, tree, retired); err != nil {
		return err
	}
	if err := m.deleteStoredTree(ctx, sess.ID, tree); err != nil && !errors.Is(err, store.ErrSessionNotFound) {
		return err
	}
	m.forgetTree(ctx, tree, scratchNames)
	return nil
}
