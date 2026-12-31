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
	for _, id := range tree {
		if m.workers != nil && strings.TrimSpace(id) == strings.TrimSpace(sess.ID) {
			if err := m.workers.AbortAllWorkers(ctx, id, sess.ProjectID, "project deletion"); err != nil {
				return fmt.Errorf("stop workers of chat %s: %w", id, err)
			}
		}
		if err := m.DisposeRuntime(ctx, id); err != nil {
			return fmt.Errorf("dispose session runtime: %w", err)
		}
		if m.queue != nil {
			m.queue.Clear(id)
		}
		retired()
	}
	if err := m.deleteStoredTree(ctx, sess.ID, tree); err != nil && !errors.Is(err, store.ErrSessionNotFound) {
		return err
	}
	m.removeScratch(ctx, scratchNames)
	for _, id := range tree {
		m.Gate.Forget(id)
	}
	return nil
}
