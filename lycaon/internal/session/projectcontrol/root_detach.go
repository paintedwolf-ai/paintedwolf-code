package projectcontrol

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	rootDetachReason       = "folder removal"
	projectDeleteReason    = "project deletion"
	forceStopSettleTimeout = 30 * time.Second
	forceStopPollInterval  = 100 * time.Millisecond
)

// StillInUseError reports work that a forced removal could not end. The folder
// or project stays until a later attempt ends it.
type StillInUseError struct {
	Dependents RootDependents
	// Unconfirmed is set when work or documents appeared that the person had not
	// agreed to end.
	Unconfirmed bool
	// LeftFiles are the files that the attempt found an interrupted merge to
	// leave changed, whether or not it then closed the change.
	LeftFiles []string
	Err       error
}

// MergedFiles names the files that interrupted merges leave changed, those of
// the attempt and those of the changes still open.
func (e *StillInUseError) MergedFiles() []string {
	return projectroot.UnionPaths(e.LeftFiles, e.Dependents.MergedFiles())
}

func (e *StillInUseError) Error() string {
	message := "project work did not end"
	if e.Unconfirmed {
		message = "project work changed while it was being stopped"
	} else if running := e.Dependents.Running(); len(running) > 0 {
		message = "could not stop " + strings.Join(running, ", ")
	}
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

func (e *StillInUseError) Unwrap() error { return e.Err }

// ForceCancelHooks connects a forced removal with what its caller keeps.
type ForceCancelHooks struct {
	// ReadDocuments lists the open documents, which can change while work stops.
	ReadDocuments func(context.Context) ([]RootDependentDocument, error)
	// OnWorkStopped runs before anything is asked to stop.
	OnWorkStopped func()
	// OnOverlayDiscarded runs after each change that was given up.
	OnOverlayDiscarded func()
	// LeavesChanged records files that interrupted merges leave changed, before
	// the changes that name them are closed.
	LeavesChanged func([]string) error
}

func (h ForceCancelHooks) withDefaults() ForceCancelHooks {
	nothing := func() {}
	if h.OnWorkStopped == nil {
		h.OnWorkStopped = nothing
	}
	if h.OnOverlayDiscarded == nil {
		h.OnOverlayDiscarded = nothing
	}
	if h.LeavesChanged == nil {
		h.LeavesChanged = func([]string) error { return nil }
	}
	return h
}

// ForceCancelForRootDetach ends the confirmed dependents of a root and returns
// the ended work. An error leaves the root to stay.
func (m *Service) ForceCancelForRootDetach(ctx context.Context, projectID, rootID string, confirmed RootDependents, hooks ForceCancelHooks) (RootDependents, error) {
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
	return m.forceCancelDependents(ctx, forcedRemoval{
		projectID: projectID, folder: bgprocess.Folder{RootID: rootID, Dir: detached.Path},
		reason:      fmt.Sprintf("%s: %s", rootDetachReason, detached.Path),
		termination: bgprocess.TerminationRootDetached,
		hooks:       hooks.withDefaults(),
	}, confirmed)
}

// ForceCancelForProjectDelete ends the confirmed dependents of a project before
// it is deleted and returns the ended work. An error leaves the project to stay.
func (m *Service) ForceCancelForProjectDelete(ctx context.Context, projectID string, confirmed RootDependents, hooks ForceCancelHooks) (RootDependents, error) {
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
		hooks:       hooks.withDefaults(),
	}, confirmed)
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

// forcedRemoval is a removal that ends the work of what it takes away. Without
// a rootID it takes the project.
type forcedRemoval struct {
	projectID   string
	folder      bgprocess.Folder
	reason      string
	termination bgprocess.TerminationReason
	hooks       ForceCancelHooks
}

// forceCancelDependents stops everything that runs before it gives up a change,
// so that a stop that fails costs no result of a worker.
func (m *Service) forceCancelDependents(ctx context.Context, removal forcedRemoval, confirmed RootDependents) (RootDependents, error) {
	ctx = bgprocess.WithTerminationReason(ctx, removal.termination)
	stopErr := m.stopConfirmed(ctx, removal, confirmed)
	open, err := m.awaitStopped(ctx, removal, confirmed, stopErr)
	if err != nil {
		return RootDependents{}, err
	}
	// Closing a change also closes the ones built on it, whose files only this list names.
	if err := removal.hooks.LeavesChanged(open.MergedFiles()); err != nil {
		return RootDependents{}, err
	}
	givenUp, leftFiles, giveUpErr := m.giveUpChanges(ctx, open.Overlays, removal)
	left, err := m.CurrentDependents(ctx, removal.projectID, removal.folder.RootID, nil)
	if err := errors.Join(giveUpErr, err); left.HasAny() || err != nil {
		if left.HasAny() || len(leftFiles) > 0 {
			left.Documents = open.Documents
			err = &StillInUseError{Dependents: left, LeftFiles: leftFiles, Err: err}
		}
		return RootDependents{}, err
	}
	stopped, err := m.stoppedWorkers(ctx, removal.projectID, confirmed.Workers)
	if err != nil {
		return RootDependents{}, err
	}
	ended := confirmed
	ended.Workers, ended.Overlays = stopped, givenUp
	return ended, nil
}

func (m *Service) stopConfirmed(ctx context.Context, removal forcedRemoval, confirmed RootDependents) error {
	if len(confirmed.Sessions)+len(confirmed.Workers)+len(confirmed.BackgroundProcesses) > 0 {
		removal.hooks.OnWorkStopped()
	}
	// Turns end first, since they start workers and merge changes.
	errs := []error{m.stopTurns(ctx, confirmed.Sessions, removal.reason)}
	if m.workerAbort != nil && len(confirmed.Workers) > 0 {
		jobs := make([]string, 0, len(confirmed.Workers))
		for _, w := range confirmed.Workers {
			jobs = append(jobs, w.JobID)
		}
		errs = append(errs, m.workerAbort.AbortWorkerJobs(ctx, removal.projectID, jobs, removal.reason))
	}
	if len(confirmed.BackgroundProcesses) > 0 {
		errs = append(errs, m.stopCommands(ctx, removal.projectID, removal.folder, removal.termination, confirmed.BackgroundProcesses))
	}
	return errors.Join(errs...)
}

// awaitStopped waits until nothing runs any more and returns the open changes
// and documents. What a stop reported does not matter once its work is gone.
func (m *Service) awaitStopped(ctx context.Context, removal forcedRemoval, confirmed RootDependents, stopErr error) (RootDependents, error) {
	deadline := time.Now().Add(forceStopSettleTimeout)
	for {
		if err := ctx.Err(); err != nil {
			return RootDependents{}, err
		}
		live, err := m.CurrentDependents(ctx, removal.projectID, removal.folder.RootID, removal.hooks.ReadDocuments)
		if err != nil {
			return RootDependents{}, errors.Join(stopErr, err)
		}
		if confirmed.Adds(live) {
			return RootDependents{}, &StillInUseError{Dependents: live, Unconfirmed: true}
		}
		if len(live.Running()) == 0 {
			return live, nil
		}
		if !time.Now().Before(deadline) {
			return RootDependents{}, &StillInUseError{Dependents: live, Err: stopErr}
		}
		timer := time.NewTimer(forceStopPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return RootDependents{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// CurrentDependents reads what uses the folder, or the whole project without a
// rootID, with the open documents that readDocuments lists.
func (m *Service) CurrentDependents(ctx context.Context, projectID, rootID string, readDocuments func(context.Context) ([]RootDependentDocument, error)) (RootDependents, error) {
	var live RootDependents
	var err error
	if rootID != "" {
		live, err = m.RootDependents(ctx, projectID, rootID)
	} else {
		live, err = m.ProjectDependents(ctx, projectID)
	}
	if err != nil || readDocuments == nil {
		return live, err
	}
	live.Documents, err = readDocuments(ctx)
	return live, err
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
		// The person did not stop this turn; it lost its folder.
		if err := m.sessionStore.UpdateSession(ctx, sess.SessionID, func(stopped *api.Session) {
			if stopped.Status == api.SessionStatusIdle {
				stopped.IdleDisposition = api.SessionIdleDispositionTurnError
			}
		}); err != nil {
			errs = append(errs, fmt.Errorf("record how chat %s ended: %w", sess.SessionID, err))
			continue
		}
		m.status.PublishIdle(ctx, sess.SessionID)
	}
	return errors.Join(errs...)
}

// giveUpChanges rejects open changes up to the first that cannot be closed, and
// returns the closed ones and the files that interrupted merges leave changed.
// Rejecting one also closes the changes built on it.
func (m *Service) giveUpChanges(ctx context.Context, open []RootDependentOverlay, removal forcedRemoval) ([]RootDependentOverlay, []string, error) {
	var closed []RootDependentOverlay
	var leftFiles []string
	withAnother := map[string]bool{}
	for _, change := range open {
		if !withAnother[change.JobID] {
			if err := ctx.Err(); err != nil {
				return closed, leftFiles, err
			}
			out, err := m.giveUp(ctx, change, removal)
			change.MergedFiles = out.MergedFiles
			leftFiles = append(leftFiles, change.MergedFiles...)
			for _, id := range slices.Concat(out.Orphaned, out.Later) {
				withAnother[id] = true
			}
			if err != nil {
				if out.OverlayID == "" {
					return closed, leftFiles, fmt.Errorf("give up change %s: %w", cmp.Or(change.Worker, change.OverlayID), err)
				}
				slog.WarnContext(ctx, "chat did not hear of a change that a removal closed", "session_id", change.SessionID, "overlay_id", change.OverlayID, "err", err)
			}
		} else {
			leftFiles = append(leftFiles, change.MergedFiles...)
		}
		removal.hooks.OnOverlayDiscarded()
		closed = append(closed, change)
	}
	return closed, leftFiles, nil
}

// giveUp rejects a change, or gives it up without a review when its job cannot
// be read.
func (m *Service) giveUp(ctx context.Context, change RootDependentOverlay, removal forcedRemoval) (api.OverlayRejectOutcome, error) {
	if !change.Unreadable {
		return m.GiveUpChange(ctx, change.SessionID, change.OverlayID, removal.reason, removal.hooks.LeavesChanged)
	}
	if m.changes == nil {
		return api.OverlayRejectOutcome{}, errors.New("giving up changes not configured")
	}
	return api.OverlayRejectOutcome{}, m.changes.DiscardUnreadable(ctx, change.SessionID, change.JobID)
}

func (m *Service) stopCommands(ctx context.Context, projectID string, folder bgprocess.Folder, reason bgprocess.TerminationReason, commands []RootDependentBackgroundProcess) error {
	if m.processes == nil {
		return nil
	}
	sessions, err := m.projectSessionIDs(ctx, projectID)
	if err != nil {
		return err
	}
	if reason == bgprocess.TerminationProjectDeleted {
		return settledStop(ctx, projectID, m.processes.Lifecycle.StopForProjectDeletion(ctx, projectID, sessions))
	}
	handles := make([]bgprocess.RootProcess, 0, len(commands))
	for _, proc := range commands {
		handles = append(handles, bgprocess.RootProcess{Handle: proc.ProjectBackgroundProcess.ProcessID, SessionID: proc.ProjectBackgroundProcess.SessionID})
	}
	return settledStop(ctx, projectID, m.processes.Lifecycle.StopUnderRoot(ctx, projectID, sessions, folder, handles, reason))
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
