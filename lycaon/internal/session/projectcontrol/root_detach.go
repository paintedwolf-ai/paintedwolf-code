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

// DependentsChangedError reports that new dependents appeared after the caller's
// confirmed list, so the caller should re-confirm the refreshed set.
type DependentsChangedError struct {
	Dependents RootDependents
}

func (e *DependentsChangedError) Error() string {
	return "in-flight dependents changed while stopping"
}

// ForceStopError reports that one or more dependents could not be stopped or
// discarded and remain active.
type ForceStopError struct {
	Message string
	Err     error
}

func (e *ForceStopError) Error() string { return e.Message }
func (e *ForceStopError) Unwrap() error { return e.Err }

type workerJobAborter interface {
	AbortWorkerJobs(ctx context.Context, projectID string, jobIDs []string, reason string) error
}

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

	// Phase 1: stop all running items (commands, chats, workers), continuing
	// past errors and leaving unmerged overlays untouched.
	var stopErrs []error
	if m.processes != nil && len(dependents.BackgroundProcesses) > 0 {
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
			stopErrs = append(stopErrs, err)
		}
	}
	for _, sess := range dependents.Sessions {
		sessionID := strings.TrimSpace(sess.SessionID)
		if sessionID == "" {
			continue
		}
		if err := m.stops.Abort(ctx, sessionID, reason); err != nil {
			stopErrs = append(stopErrs, fmt.Errorf("abort session %s: %w", sessionID, err))
			continue
		}
		m.status.PublishIdle(ctx, sessionID, api.SessionIdleDispositionTurnError)
	}
	if m.workerAbort != nil && len(dependents.Workers) > 0 {
		jobIDs := make([]string, 0, len(dependents.Workers))
		for _, w := range dependents.Workers {
			if id := strings.TrimSpace(w.JobID); id != "" {
				jobIDs = append(jobIDs, id)
			}
		}
		if aborter, ok := m.workerAbort.(workerJobAborter); ok {
			if err := aborter.AbortWorkerJobs(ctx, projectID, jobIDs, reason); err != nil {
				stopErrs = append(stopErrs, err)
			}
		} else if rootID != "" {
			if err := m.workerAbort.AbortWorkersForRoot(ctx, projectID, rootID, roots, reason); err != nil {
				stopErrs = append(stopErrs, fmt.Errorf("abort workers for folder %s: %w", rootID, err))
			}
		} else {
			if err := m.workerAbort.AbortWorkersForProject(ctx, projectID, reason); err != nil {
				stopErrs = append(stopErrs, fmt.Errorf("abort workers for project %s: %w", projectID, err))
			}
		}
	}

	// Phase 2: re-read the live dependents list. The live list decides: items
	// already gone are done, new items require re-confirmation, and any
	// still-running item ends with a failure before any overlay is discarded.
	live, err := m.recheckDependents(ctx, projectID, rootID)
	if err != nil {
		return err
	}
	if hasUnconfirmedDependents(dependents, live) {
		return &DependentsChangedError{Dependents: live}
	}
	if names := stillRunningDependentNames(live); len(names) > 0 {
		joined := errors.Join(stopErrs...)
		msg := fmt.Sprintf("could not stop %s", strings.Join(names, ", "))
		if joined != nil {
			msg = fmt.Sprintf("%s: %v", msg, joined)
		}
		return &ForceStopError{Message: msg, Err: joined}
	}

	// Phase 3: discard unmerged overlays last, only after all running items are gone.
	for _, overlay := range live.Overlays {
		sessionID := strings.TrimSpace(overlay.SessionID)
		overlayID := strings.TrimSpace(overlay.OverlayID)
		if sessionID == "" || overlayID == "" {
			continue
		}
		if _, err := m.RejectOverlay(ctx, sessionID, overlayID, reason); err != nil {
			after, recheckErr := m.recheckDependents(ctx, projectID, rootID)
			if recheckErr != nil {
				return recheckErr
			}
			if containsOverlay(after.Overlays, overlayID) {
				return &ForceStopError{
					Message: fmt.Sprintf("could not discard unmerged worker result %s: %v", overlayID, err),
					Err:     err,
				}
			}
		}
	}
	m.enqueueRootDetachCanceledKick(ctx, projectID, rootID, detachedLabel, dependents)
	return nil
}

func (m *Service) recheckDependents(ctx context.Context, projectID, rootID string) (RootDependents, error) {
	if rootID != "" {
		return m.RootDependents(ctx, projectID, rootID)
	}
	return m.ProjectDependents(ctx, projectID)
}

func hasUnconfirmedDependents(confirmed, live RootDependents) bool {
	workers := make(map[string]struct{}, len(confirmed.Workers))
	for _, w := range confirmed.Workers {
		workers[w.JobID] = struct{}{}
	}
	for _, w := range live.Workers {
		if _, ok := workers[w.JobID]; !ok {
			return true
		}
	}
	sessions := make(map[string]struct{}, len(confirmed.Sessions))
	for _, s := range confirmed.Sessions {
		sessions[s.SessionID] = struct{}{}
	}
	for _, s := range live.Sessions {
		if _, ok := sessions[s.SessionID]; !ok {
			return true
		}
	}
	procs := make(map[string]struct{}, len(confirmed.BackgroundProcesses))
	for _, p := range confirmed.BackgroundProcesses {
		procs[p.SessionID+"/"+p.Handle] = struct{}{}
	}
	for _, p := range live.BackgroundProcesses {
		if _, ok := procs[p.SessionID+"/"+p.Handle]; !ok {
			return true
		}
	}
	overlays := make(map[string]struct{}, len(confirmed.Overlays))
	for _, o := range confirmed.Overlays {
		overlays[o.OverlayID] = struct{}{}
	}
	for _, o := range live.Overlays {
		if _, ok := overlays[o.OverlayID]; !ok {
			return true
		}
	}
	return false
}

func stillRunningDependentNames(live RootDependents) []string {
	var names []string
	for _, s := range live.Sessions {
		label := strings.TrimSpace(s.Title)
		if label == "" {
			label = strings.TrimSpace(s.SessionID)
		}
		if label != "" {
			names = append(names, fmt.Sprintf("chat %s", label))
		}
	}
	for _, w := range live.Workers {
		if id := strings.TrimSpace(w.JobID); id != "" {
			names = append(names, fmt.Sprintf("worker %s", id))
		}
	}
	for _, p := range live.BackgroundProcesses {
		label := strings.TrimSpace(p.Command)
		if label == "" {
			label = strings.TrimSpace(p.Handle)
		}
		if label != "" {
			names = append(names, fmt.Sprintf("command %s", label))
		}
	}
	return names
}

func containsOverlay(overlays []RootDependentOverlay, overlayID string) bool {
	for _, o := range overlays {
		if strings.TrimSpace(o.OverlayID) == overlayID {
			return true
		}
	}
	return false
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
