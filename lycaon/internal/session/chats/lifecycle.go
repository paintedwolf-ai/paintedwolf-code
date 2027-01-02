package chats

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// ErrSessionBusy rejects a hard delete while a turn is running.
var ErrSessionBusy = errors.New("session has a turn in flight")

// ErrWorkerChildLifecycle rejects chat lifecycle changes on worker sessions.
var ErrWorkerChildLifecycle = errors.New("worker child sessions have no chat lifecycle")

// ErrSessionWorktreeBound protects a checkout bound to a session.
var ErrSessionWorktreeBound = errors.New("unbind this chat's worktree before deleting it")

// ErrSessionBackgroundChanged reports live background processes outside the confirmed set.
var ErrSessionBackgroundChanged = bgprocess.ErrSessionBackgroundChanged

// ErrInvalidDeleteAdmission rejects malformed deletion admission parameters.
var ErrInvalidDeleteAdmission = errors.New("invalid background_admission parameters")

// DeleteAdmissionMode selects how DeleteWithOptions admits live background work.
type DeleteAdmissionMode string

const (
	DeleteAdmissionLegacy    DeleteAdmissionMode = ""
	DeleteAdmissionReviewed  DeleteAdmissionMode = "reviewed"
	DeleteAdmissionUncertain DeleteAdmissionMode = "uncertain"
)

// DeleteOptions carries optional conditional admission for live background processes.
type DeleteOptions struct {
	BackgroundAdmission         DeleteAdmissionMode
	ExpectedBackgroundProcesses []string
}

// ErrInvalidSessionListCursor rejects a page cursor that does not belong to
// the query. It wraps the pagecursor.ErrInvalid or pagecursor.ErrExpired failure.
var ErrInvalidSessionListCursor = errors.New("invalid session list cursor")

var sessionListPages = pagecursor.For[store.SummaryCursor]("session_list")

// ListProjectSessions pages a project's chat sessions.
func (m *Service) ListProjectSessions(ctx context.Context, q store.SummaryQuery) (wire.SessionListPage, error) {
	if m == nil || (m.sessionStore == nil) {
		return wire.SessionListPage{}, fmt.Errorf("session manager not configured")
	}
	if q.Cursor != "" {
		cursor, err := sessionListPages.Decode(q.Cursor, sessionListScope(q))
		if err != nil {
			return wire.SessionListPage{}, fmt.Errorf("%w: %w", ErrInvalidSessionListCursor, err)
		}
		q.After = &cursor
	}
	result, err := m.sessionStore.ListProjectSummaries(ctx, q)
	if err != nil {
		return wire.SessionListPage{}, err
	}
	page := wire.SessionListPage{
		Sessions: result.Sessions,
		Total:    result.Total,
	}
	if m.processes != nil && len(page.Sessions) > 0 {
		counts := m.processes.SessionBackgroundRunningCounts(q.ProjectID)
		for i := range page.Sessions {
			page.Sessions[i].BackgroundRunning = counts[page.Sessions[i].ID]
		}
	}
	if result.Next != nil {
		page.NextCursor, err = sessionListPages.Encode(sessionListScope(q), *result.Next)
		if err != nil {
			return wire.SessionListPage{}, err
		}
	}
	return page, nil
}

func sessionListScope(q store.SummaryQuery) string {
	pinned := "any"
	if q.Pinned != nil {
		pinned = fmt.Sprintf("%t", *q.Pinned)
	}
	return pagecursor.Scope(strings.TrimSpace(q.ProjectID), fmt.Sprintf("%t", q.Archived), pinned,
		db.TitleFold(strings.TrimSpace(q.TitleQuery)), string(q.Sort), string(q.Order))
}

// SetArchived changes session list membership.
func (m *Service) SetArchived(ctx context.Context, id string, archived bool) (*wire.Session, error) {
	sess, err := m.changeLifecycle(ctx, id, func(id string) error {
		return m.sessionStore.UpdateSession(ctx, id, func(sess *wire.Session) {
			if !archived {
				sess.ArchivedAt = nil
			} else if sess.ArchivedAt == nil {
				now := time.Now().UTC()
				sess.ArchivedAt = &now
			}
		})
	})
	if err == nil && archived && m.onUnavailable != nil {
		m.onUnavailable(ctx, strings.TrimSpace(id))
	}
	return sess, err
}

// SetPinned adds a chat to the end of its project's pinned order, or removes it.
func (m *Service) SetPinned(ctx context.Context, id string, pinned bool) (*wire.Session, error) {
	return m.changeLifecycle(ctx, id, func(id string) error {
		if pinned {
			return m.sessionStore.PinSession(ctx, id)
		}
		return m.sessionStore.UnpinSession(ctx, id)
	})
}

// MovePinned places a pinned chat at a 1-based position in its project's pinned order.
func (m *Service) MovePinned(ctx context.Context, id string, position int) (*wire.Session, error) {
	return m.changeLifecycle(ctx, id, func(id string) error {
		return m.sessionStore.MovePinnedSession(ctx, id, position)
	})
}

// changeLifecycle applies one chat lifecycle write and returns the result.
func (m *Service) changeLifecycle(ctx context.Context, id string, write func(id string) error) (*wire.Session, error) {
	if m == nil || (m.sessionStore == nil) {
		return nil, fmt.Errorf("session manager not configured")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, store.ErrSessionNotFound
	}
	current, err := m.sessionStore.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if current.IsWorkerChild() {
		return nil, ErrWorkerChildLifecycle
	}
	if err := write(id); err != nil {
		return nil, err
	}
	return m.sessionStore.Get(ctx, id)
}

// Delete disposes live children before removing session history.
func (m *Service) Delete(ctx context.Context, id string) error {
	return m.DeleteWithOptions(ctx, id, DeleteOptions{})
}

// DeleteWithOptions disposes live children after verifying any conditional background admission.
func (m *Service) DeleteWithOptions(ctx context.Context, id string, opts DeleteOptions) error {
	if m == nil || (m.sessionStore == nil) {
		return fmt.Errorf("session manager not configured")
	}
	mode := DeleteAdmissionMode(strings.TrimSpace(string(opts.BackgroundAdmission)))
	switch mode {
	case DeleteAdmissionLegacy, DeleteAdmissionUncertain:
		if len(opts.ExpectedBackgroundProcesses) > 0 {
			return fmt.Errorf("%w: expected_background_processes requires background_admission=reviewed", ErrInvalidDeleteAdmission)
		}
	case DeleteAdmissionReviewed:
	default:
		return fmt.Errorf("%w: unsupported background_admission %q", ErrInvalidDeleteAdmission, mode)
	}
	expected := make(map[string]struct{}, len(opts.ExpectedBackgroundProcesses))
	for _, raw := range opts.ExpectedBackgroundProcesses {
		handle := strings.TrimSpace(raw)
		if handle == "" {
			return fmt.Errorf("%w: expected_background_processes entries must be non-empty", ErrInvalidDeleteAdmission)
		}
		expected[handle] = struct{}{}
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return store.ErrSessionNotFound
	}
	lock := m.prompt.Acquire(id)
	if !lock.TryLock() {
		return ErrSessionBusy
	}
	defer lock.Unlock()
	sess, err := m.sessionStore.Get(ctx, id)
	if err != nil {
		return err
	}
	// Damaged child rows remain eligible for cleanup.
	if sess.IsWorkerChild() && (sess.Mode == wire.SessionModeAgent || sess.Mode == wire.SessionModeAsk) {
		return ErrWorkerChildLifecycle
	}
	if sess.Status == wire.SessionStatusBusy {
		return ErrSessionBusy
	}
	if _, bound, err := m.sessionStore.GetWorktreeBinding(ctx, id); err != nil {
		return err
	} else if bound {
		return ErrSessionWorktreeBound
	}
	deleteSet, err := m.sessionStore.SessionDeleteSet(ctx, id)
	if err != nil {
		return err
	}
	scratchNames, err := m.scratchNames(ctx, deleteSet)
	if err != nil {
		return err
	}
	if m.processes != nil {
		scopeIDs := make([]string, 0, len(deleteSet)+1)
		scopeIDs = append(scopeIDs, id)
		scopeIDs = append(scopeIDs, deleteSet...)
		releaseFence, err := m.processes.BeginSessionDeletion(scopeIDs, mode == DeleteAdmissionReviewed, expected)
		if err != nil {
			return err
		}
		defer releaseFence()
	}
	ctx = bgprocess.WithTerminationReason(ctx, bgprocess.TerminationChatDeleted)
	if m.workers != nil {
		if err := m.workers.AbortAllWorkers(ctx, id, sess.ProjectID, "session deleted"); err != nil && !exec.OnlyProgramsLeft(err) {
			return fmt.Errorf("dispose session workers: %w", err)
		}
	}
	if err := m.disposeTree(ctx, deleteSet, func() {}); err != nil {
		return err
	}
	if m.settlements != nil {
		if err := m.settlements.StopSettlements(ctx, deleteSet); err != nil {
			return fmt.Errorf("stop unfinished file changes: %w", err)
		}
	}
	checkpointStore, checkpointErr := m.Captures.ForSession(ctx, id)
	if errors.Is(checkpointErr, checkpointcontrol.ErrCheckpointRootUnset) {
		checkpointErr = nil
	}
	if err := m.deleteStoredTree(ctx, id, deleteSet); errors.Is(err, workerrecords.ErrRoundUnsettled) {
		return errors.Join(ErrSessionBusy, err)
	} else if err != nil {
		return err
	}
	if checkpointErr == nil && checkpointStore != nil {
		checkpointErr = m.Captures.Capture.DropSession(ctx, checkpointStore, id)
	}
	if checkpointErr != nil {
		slog.WarnContext(ctx, "remove deleted session checkpoints", "session_id", id, "error", checkpointErr)
	}
	m.forgetTree(ctx, deleteSet, scratchNames)
	if m.onUnavailable != nil {
		m.onUnavailable(ctx, id)
	}
	if m.onDeleted != nil {
		m.onDeleted(ctx, sess.ProjectID)
	}
	if m.events != nil {
		m.events.PublishAttention(ctx)
	}
	return nil
}

// disposeTree ends the runtime of every session of a tree that is being deleted,
// while the sessions can still be read. disposed is called after each one.
func (m *Service) disposeTree(ctx context.Context, tree []string, disposed func()) error {
	for _, id := range tree {
		if err := m.disposeDeleted(ctx, id); err != nil {
			return err
		}
		disposed()
	}
	return nil
}

// forgetTree drops what the host still holds of sessions that are gone.
func (m *Service) forgetTree(ctx context.Context, tree, scratchNames []string) {
	m.removeScratch(ctx, tree, scratchNames)
	for _, id := range tree {
		if m.resources != nil {
			if err := m.resources.ForgetDisposed(resourcelifecycle.SessionScope(id)); err != nil {
				slog.WarnContext(ctx, "forget deleted session resource scope", "session_id", id, "error", err)
			}
		}
		m.Gate.Forget(id)
	}
}

// deleteStoredTree releases command history only after the tree is gone.
// A finished worker's runtime may have been disposed long before its parent.
func (m *Service) deleteStoredTree(ctx context.Context, id string, deleteSet []string) error {
	if m.queue != nil {
		for _, sessionID := range deleteSet {
			m.queue.Clear(sessionID)
		}
	}
	if err := m.sessionStore.Delete(ctx, id); err != nil {
		return err
	}
	if m.processes != nil {
		reason := bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationChatDeleted)
		for _, sessionID := range deleteSet {
			if err := m.processes.Lifecycle.DisposeSession(ctx, sessionID, reason); err != nil {
				slog.WarnContext(ctx, "release deleted chat output", "session_id", sessionID, "error", err)
			}
		}
	}
	return nil
}

// StopPrograms ends every program that the session's commands started, and returns
// exec.ErrStopIncomplete if one may be left. The chat keeps its place in the
// numbered output until it is deleted from the store.
func (m *Service) StopPrograms(ctx context.Context, id string) error {
	if m == nil || m.processes == nil {
		return nil
	}
	return m.processes.Lifecycle.DrainSession(ctx, id, bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationChatDeleted))
}

// disposeDeleted ends the runtime of a session that is being deleted. A program that
// cannot be ended does not keep the chat, only the scratch folder that it may use.
func (m *Service) disposeDeleted(ctx context.Context, id string) error {
	err := m.StopPrograms(ctx, id)
	if exec.OnlyProgramsLeft(err) {
		slog.WarnContext(ctx, "a program of a deleted chat may still run", "session_id", id, "err", err)
		err = nil
	}
	if err == nil {
		err = m.DisposeRuntime(ctx, id)
	}
	if err != nil {
		return fmt.Errorf("dispose session runtime: %w", err)
	}
	return nil
}

func (m *Service) DisposeRuntime(ctx context.Context, id string) error {
	if m == nil || m.resources == nil {
		return nil
	}
	return m.resources.Dispose(ctx, resourcelifecycle.SessionScope(id))
}

func (m *Service) ResetRuntime(ctx context.Context, id string) error {
	if m == nil || m.resources == nil {
		return nil
	}
	return m.resources.Reset(ctx, resourcelifecycle.SessionScope(id))
}

func (m *Service) ReleaseRuntime(ctx context.Context, id string) error {
	if m == nil || m.resources == nil {
		return nil
	}
	return m.resources.Release(ctx, resourcelifecycle.SessionScope(id))
}

// UnarchiveOnPrompt restores a prompted session to the working set.
func (m *Service) UnarchiveOnPrompt(ctx context.Context, sess *wire.Session) error {
	if m == nil || (m.sessionStore == nil) || sess == nil || sess.ArchivedAt == nil {
		return nil
	}
	if err := m.sessionStore.UpdateSession(ctx, sess.ID, func(s *wire.Session) {
		s.ArchivedAt = nil
	}); err != nil {
		return err
	}
	sess.ArchivedAt = nil
	return nil
}
