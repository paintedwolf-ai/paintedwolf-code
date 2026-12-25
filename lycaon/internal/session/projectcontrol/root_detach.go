package projectcontrol

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

const rootDetachCancelReason = "folder removed"

// ForceCancelForRootDetach cleanly stops every dependent before the root row is removed.
func (m *Service) ForceCancelForRootDetach(ctx context.Context, projectID, rootID string, dependents RootDependents, detachedPath string) error {
	if m == nil {
		return fmt.Errorf("session manager not configured")
	}
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	if projectID == "" || rootID == "" {
		return fmt.Errorf("project_id and root_id required")
	}
	reason := rootDetachCancelReason
	if path := strings.TrimSpace(detachedPath); path != "" {
		reason = fmt.Sprintf("%s: %s", rootDetachCancelReason, path)
	}
	ctx = bgprocess.WithTerminationReason(ctx, bgprocess.TerminationRootDetached)
	return m.forceCancelDependents(ctx, projectID, rootID, dependents, reason, detachedPath)
}

// ForceCancelForProjectDelete stops dependents across every root before project delete.
func (m *Service) ForceCancelForProjectDelete(ctx context.Context, projectID string, dependents RootDependents) error {
	if m == nil {
		return fmt.Errorf("session manager not configured")
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return fmt.Errorf("project_id required")
	}
	ctx = bgprocess.WithTerminationReason(ctx, bgprocess.TerminationProjectDeleted)
	return m.forceCancelDependents(ctx, projectID, "", dependents, "project deleted", "")
}

func (m *Service) forceCancelDependents(ctx context.Context, projectID, rootID string, dependents RootDependents, reason, detachedPath string) error {
	var roots []projectroot.RootRef
	if m.projects != nil {
		if p, err := m.projects.Get(ctx, projectID); err == nil && p != nil {
			roots = p.SourceRoots()
		}
	}
	detachedLabel := ""
	if rootID != "" {
		if detached, ok := projectroot.RootRefByID(roots, rootID); ok {
			if strings.TrimSpace(detachedPath) == "" {
				detachedPath = detached.Path
			}
			detachedLabel = detached.Label
		}
	}
	if m.workerAbort != nil {
		if rootID != "" {
			_ = m.workerAbort.AbortWorkersForRoot(ctx, projectID, rootID, roots, reason)
		} else {
			for _, root := range roots {
				_ = m.workerAbort.AbortWorkersForRoot(ctx, projectID, root.ID, roots, reason)
			}
		}
	}
	for _, overlay := range dependents.Overlays {
		sessionID := strings.TrimSpace(overlay.SessionID)
		overlayID := strings.TrimSpace(overlay.OverlayID)
		if sessionID == "" || overlayID == "" {
			continue
		}
		_, _ = m.RejectOverlay(ctx, sessionID, overlayID, reason)
	}
	var errs []error
	for _, sess := range dependents.Sessions {
		sessionID := strings.TrimSpace(sess.SessionID)
		if sessionID == "" {
			continue
		}
		_ = m.stops.Abort(ctx, sessionID, reason)
		// The person did not stop this turn; it lost its folder.
		if err := m.sessionStore.UpdateSession(ctx, sessionID, func(stopped *api.Session) {
			if stopped.Status == api.SessionStatusIdle {
				stopped.IdleDisposition = api.SessionIdleDispositionTurnError
			}
		}); err != nil {
			errs = append(errs, fmt.Errorf("record lost folder for session %s: %w", sessionID, err))
			continue
		}
		m.status.PublishIdle(ctx, sessionID)
	}
	if m.processes != nil {
		stopReason := bgprocess.TerminationRootDetached
		if rootID == "" {
			stopReason = bgprocess.TerminationProjectDeleted
		}
		handles := make([]bgprocess.RootProcess, 0, len(dependents.BackgroundProcesses))
		for _, proc := range dependents.BackgroundProcesses {
			handles = append(handles, bgprocess.RootProcess{
				Handle:    proc.Handle,
				SessionID: proc.SessionID,
				Cwd:       proc.Cwd,
			})
		}
		if err := m.processes.Lifecycle.StopUnderRoot(ctx, projectID, m.projectSessionIDs(ctx, projectID), detachedPath, handles, stopReason); err != nil {
			return errors.Join(append(errs, err)...)
		}
	}
	m.enqueueRootDetachCanceledKick(ctx, projectID, rootID, detachedLabel, dependents)
	return errors.Join(errs...)
}

func (m *Service) projectSessionIDs(ctx context.Context, projectID string) map[string]struct{} {
	if m == nil || (m.sessionStore == nil) {
		return nil
	}
	sessions, err := m.sessionStore.List(ctx)
	if err != nil {
		return nil
	}
	out := make(map[string]struct{}, len(sessions))
	for _, sess := range sessions {
		if sess != nil && sess.ProjectID == projectID {
			out[sess.ID] = struct{}{}
		}
	}
	return out
}

func (m *Service) enqueueRootDetachCanceledKick(ctx context.Context, projectID, rootID, detachedLabel string, dependents RootDependents) {
	if m == nil || (m.sessionStore == nil) || (len(dependents.Workers) == 0 && len(dependents.Overlays) == 0 && len(dependents.Sessions) == 0) {
		return
	}
	sessions, err := m.sessionStore.List(ctx)
	if err != nil {
		return
	}
	workers := make([]map[string]any, 0, len(dependents.Workers))
	for _, w := range dependents.Workers {
		workers = append(workers, map[string]any{
			"worker":     m.names.Name(ctx, w.JobID),
			"session_id": w.SessionID,
			"agent_type": w.AgentType,
			"reason":     rootDetachCancelReason,
		})
	}
	overlays := make([]map[string]any, 0, len(dependents.Overlays))
	for _, o := range dependents.Overlays {
		overlays = append(overlays, map[string]any{
			"worker":     m.names.Name(ctx, o.JobID),
			"session_id": o.SessionID,
		})
	}
	data := map[string]any{
		"root_id":  rootID,
		"label":    detachedLabel,
		"workers":  workers,
		"overlays": overlays,
		"reason":   rootDetachCancelReason,
	}
	anchors := m.anchors
	for _, sess := range sessions {
		if sess == nil || sess.ProjectID != projectID {
			continue
		}
		anchors.Emit(ctx, sess.ID, anchor.ProjectRootDetachCanceled, anchor.Envelope{Vars: data})
	}
}
