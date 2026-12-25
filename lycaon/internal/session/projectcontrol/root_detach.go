package projectcontrol

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	rootDetachReason    = "folder removal"
	rootDetachedReason  = "folder removed"
	projectDeleteReason = "project deletion"
)

// StillInUseError reports work that a forced removal could not end. The folder
// or project stays until a later attempt ends it.
type StillInUseError struct {
	Dependents RootDependents
	// LeftFiles are the files that the attempt found an interrupted merge to
	// leave changed, whether or not it then closed the change.
	LeftFiles []string
	Err       error
}

// MergedFiles names the files that interrupted merges leave changed, those of
// the attempt and those of the changes still open.
func (e *StillInUseError) MergedFiles() []string {
	return idset.UnionSorted(e.LeftFiles, e.Dependents.MergedFiles())
}

// Details returns what is left and the files that merges leave changed.
func (e *StillInUseError) Details() map[string]any {
	details := e.Dependents.Details()
	if files := e.MergedFiles(); len(files) > 0 {
		details["merged_files"] = files
	}
	return details
}

func (e *StillInUseError) Error() string {
	if e.Err == nil {
		return "project work did not end"
	}
	return "project work did not end: " + e.Err.Error()
}

func (e *StillInUseError) Unwrap() error { return e.Err }

// ForceCancelForRootDetach ends every dependent of a root and returns the ended
// work. An error leaves the root to stay.
func (m *Service) ForceCancelForRootDetach(ctx context.Context, projectID, rootID string, dependents RootDependents) (RootDependents, error) {
	if m == nil {
		return RootDependents{}, fmt.Errorf("session manager not configured")
	}
	projectID = strings.TrimSpace(projectID)
	rootID = strings.TrimSpace(rootID)
	if projectID == "" || rootID == "" {
		return RootDependents{}, fmt.Errorf("project_id and root_id required")
	}
	roots, err := m.projectRoots(ctx, projectID)
	if err != nil {
		return RootDependents{}, err
	}
	detached, ok := projectroot.RootRefByID(roots, rootID)
	if !ok {
		return RootDependents{}, fmt.Errorf("%w: %s", project.ErrRootNotFound, rootID)
	}
	reason := fmt.Sprintf("%s: %s", rootDetachReason, detached.Path)
	return m.forceCancelDependents(ctx, forcedRemoval{
		projectID: projectID, path: detached.Path, reason: reason,
		termination: bgprocess.TerminationRootDetached,
		stopWorkers: func(ctx context.Context) error {
			return m.workerAbort.AbortWorkersForRoot(ctx, projectID, detached.ID, roots, reason)
		},
		inventory: func(ctx context.Context) (RootDependents, error) { return m.RootDependents(ctx, projectID, rootID) },
	}, dependents)
}

// ForceCancelForProjectDelete ends every dependent of a project before it is
// deleted and returns the ended work. An error leaves the project to stay.
func (m *Service) ForceCancelForProjectDelete(ctx context.Context, projectID string, dependents RootDependents) (RootDependents, error) {
	if m == nil {
		return RootDependents{}, fmt.Errorf("session manager not configured")
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return RootDependents{}, fmt.Errorf("project_id required")
	}
	return m.forceCancelDependents(ctx, forcedRemoval{
		projectID: projectID, reason: projectDeleteReason,
		termination: bgprocess.TerminationProjectDeleted,
		stopWorkers: func(ctx context.Context) error {
			return m.workerAbort.AbortWorkersForProject(ctx, projectID, projectDeleteReason)
		},
		inventory: func(ctx context.Context) (RootDependents, error) { return m.ProjectDependents(ctx, projectID) },
	}, dependents)
}

func (m *Service) projectRoots(ctx context.Context, projectID string) ([]projectroot.RootRef, error) {
	if m.projects == nil {
		return nil, fmt.Errorf("project registry not configured")
	}
	p, err := project.GetForRemoval(ctx, m.projects, projectID)
	if err != nil {
		return nil, err
	}
	return p.SourceRoots(), nil
}

// forcedRemoval is a removal that ends the work of what it takes away.
type forcedRemoval struct {
	projectID   string
	path        string
	reason      string
	termination bgprocess.TerminationReason
	stopWorkers func(context.Context) error
	inventory   func(context.Context) (RootDependents, error)
}

func (m *Service) forceCancelDependents(ctx context.Context, removal forcedRemoval, dependents RootDependents) (RootDependents, error) {
	ctx = bgprocess.WithTerminationReason(ctx, removal.termination)
	// Turns end first, since they start workers and merge changes.
	errs := []error{m.stopTurns(ctx, dependents.Sessions, removal.reason)}
	if m.workerAbort != nil {
		errs = append(errs, removal.stopWorkers(ctx))
	}
	// A stopped worker can leave a change that was not open before.
	open, err := removal.inventory(ctx)
	if err != nil {
		return RootDependents{}, errors.Join(append(errs, err)...)
	}
	givenUp, leftFiles, err := m.giveUpChanges(ctx, open.Overlays, removal.reason)
	errs = append(errs, err, m.stopCommands(ctx, removal, dependents.BackgroundProcesses))

	left, err := removal.inventory(ctx)
	if err := errors.Join(append(errs, err)...); left.HasAny() || err != nil {
		if left.HasAny() || len(leftFiles) > 0 {
			err = &StillInUseError{Dependents: left, LeftFiles: leftFiles, Err: err}
		}
		return RootDependents{}, err
	}
	stopped, err := m.stoppedWorkers(ctx, removal.projectID, dependents.Workers)
	if err != nil {
		return RootDependents{}, err
	}
	ended := dependents
	ended.Workers, ended.Overlays = stopped, givenUp
	return ended, nil
}

// stoppedWorkers leaves out workers that finished before the stop reached them.
func (m *Service) stoppedWorkers(ctx context.Context, projectID string, workers []RootDependentWorker) ([]RootDependentWorker, error) {
	if m.workers == nil || len(workers) == 0 {
		return nil, nil
	}
	canceled, err := m.workers.List(ctx, projectID, api.WorkerStatusCanceled)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(workers), func(w RootDependentWorker) bool {
		return !slices.ContainsFunc(canceled, func(task api.WorkerTask) bool { return task.ID == w.JobID })
	}), nil
}

func (m *Service) stopTurns(ctx context.Context, sessions []RootDependentSession, reason string) error {
	var errs []error
	for _, sess := range sessions {
		if err := m.stops.Abort(ctx, sess.SessionID, reason); err != nil {
			errs = append(errs, fmt.Errorf("stop chat %s: %w", sess.SessionID, err))
			continue
		}
		m.status.PublishIdle(ctx, sess.SessionID, api.SessionIdleDispositionTurnError)
	}
	return errors.Join(errs...)
}

// giveUpChanges rejects open changes and returns the ones it closed, and the
// files that interrupted merges leave changed. Rejecting one also closes the
// changes built on it.
func (m *Service) giveUpChanges(ctx context.Context, open []RootDependentOverlay, reason string) ([]RootDependentOverlay, []string, error) {
	var closed []RootDependentOverlay
	var leftFiles []string
	var errs []error
	withAnother := map[string]bool{}
	for _, change := range open {
		if !withAnother[change.JobID] {
			out, err := m.GiveUpChange(ctx, change.SessionID, change.OverlayID, reason)
			change.MergedFiles = out.MergedFiles
			leftFiles = append(leftFiles, out.MergedFiles...)
			for _, id := range slices.Concat(out.Orphaned, out.Later) {
				withAnother[id] = true
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("give up change %s: %w", change.OverlayID, err))
			}
			// The change can be closed although its chat did not hear of it.
			if out.OverlayID == "" {
				continue
			}
		}
		closed = append(closed, change)
	}
	return closed, leftFiles, errors.Join(errs...)
}

func (m *Service) stopCommands(ctx context.Context, removal forcedRemoval, commands []RootDependentBackgroundProcess) error {
	if m.processes == nil {
		return nil
	}
	sessions, err := m.projectSessionIDs(ctx, removal.projectID)
	if err != nil {
		return err
	}
	handles := make([]bgprocess.RootProcess, 0, len(commands))
	for _, proc := range commands {
		handles = append(handles, bgprocess.RootProcess{Handle: proc.Handle, SessionID: proc.SessionID, Cwd: proc.Cwd})
	}
	return m.processes.Lifecycle.StopUnderRoot(ctx, removal.projectID, sessions, removal.path, handles, removal.termination)
}

func (m *Service) projectSessionIDs(ctx context.Context, projectID string) (map[string]struct{}, error) {
	if m == nil || m.sessionStore == nil {
		return nil, nil
	}
	sessions, err := m.sessionStore.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(sessions))
	for _, sess := range sessions {
		if sess != nil && sess.ProjectID == projectID {
			out[sess.ID] = struct{}{}
		}
	}
	return out, nil
}

// EnqueueRootDetachCanceledKick tells the project's chats which workers and
// changes ended with a removed folder. A stopped turn is recorded in its chat.
func (m *Service) EnqueueRootDetachCanceledKick(ctx context.Context, projectID, rootID, label string, ended RootDependents) error {
	if len(ended.Workers) == 0 && len(ended.Overlays) == 0 {
		return nil
	}
	sessions, err := m.projectSessionIDs(ctx, projectID)
	if err != nil {
		return err
	}
	workers := make([]map[string]any, 0, len(ended.Workers))
	for _, w := range ended.Workers {
		workers = append(workers, map[string]any{
			"worker":     m.names.Name(ctx, w.JobID),
			"session_id": w.SessionID,
			"agent_type": w.AgentType,
			"reason":     rootDetachedReason,
		})
	}
	overlays := make([]map[string]any, 0, len(ended.Overlays))
	for _, o := range ended.Overlays {
		overlays = append(overlays, map[string]any{
			"worker":     m.names.Name(ctx, o.JobID),
			"session_id": o.SessionID,
			"files":      o.MergedFiles,
		})
	}
	data := map[string]any{
		"root_id":  rootID,
		"label":    label,
		"workers":  workers,
		"overlays": overlays,
		"reason":   rootDetachedReason,
	}
	for _, id := range slices.Sorted(maps.Keys(sessions)) {
		m.anchors.Emit(ctx, id, anchor.ProjectRootDetachCanceled, anchor.Envelope{Vars: data})
	}
	return nil
}
