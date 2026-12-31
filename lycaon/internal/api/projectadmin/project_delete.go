package projectadmin

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// projectDeletion is one attempt to delete a project. Its steps before the point
// of no return answer a user's cancel first and leave the project in place.
type projectDeletion struct {
	removal *Removal
	id      string
	force   bool
	gate    *projectremoval.CancelGate
	// dependents and digest are what the admission read found.
	dependents projectcontrol.RootDependents
	digest     string
}

// deleteProject holds the project's gates and fences while its steps run:
// admit the deletion, stop the work, recheck, pass the point of no return, clean up.
func (s *Removal) deleteProject(ctx context.Context, id string, force bool, expectedDigest string, report func(wire.ProjectRemovalProgress)) error {
	d := &projectDeletion{removal: s, id: id, force: force, gate: projectremoval.CancelGateFromContext(ctx)}
	if d.gate.IsUserCanceled(ctx) {
		return d.cancelFailure()
	}
	release, waitForDrain, err := s.acquireProjectDeletion(ctx, id)
	if err != nil {
		return d.preCommitErr(ctx, err)
	}
	var resumeWatch func()
	deleted := false
	defer func() {
		if resumeWatch != nil {
			resumeWatch()
		}
		release()
		if resumeWatch != nil && !deleted {
			s.sourceWatch.ScheduleSourceWatchIfActive(context.WithoutCancel(ctx), id)
		}
	}()
	p, err := project.GetForRemoval(ctx, s.Registry, id)
	if err != nil {
		return d.preCommitErr(ctx, err)
	}
	unfenceBg := s.Sessions.ProjectControl.FenceProjectBackground(id)
	defer unfenceBg()
	removedRootPaths := rootPathsOf(p)
	if err := d.admit(ctx, expectedDigest); err != nil {
		return err
	}
	resumeCatalog, err := sourcecatalog.Process().Trees.FenceBindings(ctx, id, removedRootPaths)
	if err != nil {
		return d.preCommitErr(ctx, err)
	}
	defer resumeCatalog()
	if err := d.stopWork(ctx, waitForDrain); err != nil {
		return err
	}
	resumeWatch, err = s.sourceWatch.SuspendProjectWatch(ctx, id)
	if err != nil {
		return d.preCommitErr(ctx, err)
	}
	finalDependents, err := d.recheck(ctx)
	if err != nil {
		return err
	}
	commitCtx, err := d.passPointOfNoReturn(ctx)
	if err != nil {
		return err
	}
	removeSecretValues, err := s.deleteProjectData(commitCtx, id, force, report)
	if err != nil {
		return err
	}
	deleted = true
	return s.cleanUpDeletedProject(commitCtx, p, finalDependents, removedRootPaths, removeSecretValues, report)
}

func (d *projectDeletion) cancelFailure() error {
	return &projectremoval.Failure{
		Code:    wire.ApiErrorCodeProjectRemovalCanceled,
		Message: d.gate.CanceledMessage(),
	}
}

func (d *projectDeletion) preCommitErr(ctx context.Context, err error) error {
	if err != nil && d.gate.IsUserCanceled(ctx) {
		return d.cancelFailure()
	}
	return err
}

func (d *projectDeletion) withStoppedNote(message string) string {
	if !d.gate.WorkMayHaveBeenStopped() {
		return message
	}
	return noteStoppedWork(message)
}

func (d *projectDeletion) busyFailure(ctx context.Context, deps projectcontrol.RootDependents, digest, message string) error {
	if d.gate.IsUserCanceled(ctx) {
		return d.cancelFailure()
	}
	return projectRemovalBusyFailure(d.id, deps, digest, d.withStoppedNote(message))
}

func (d *projectDeletion) readDocuments(ctx context.Context) ([]projectcontrol.RootDependentDocument, error) {
	withDocs, err := d.removal.Roots.withEditorDocumentDependents(ctx, projectcontrol.RootDependents{}, d.id, "")
	if err != nil {
		return nil, err
	}
	return withDocs.Documents, nil
}

// admit reads the project's dependents and refuses the deletion unless there are
// none or the user confirmed exactly these.
func (d *projectDeletion) admit(ctx context.Context, expectedDigest string) error {
	dependents, err := d.removal.Sessions.ProjectControl.ProjectDependents(ctx, d.id)
	if err != nil {
		return d.preCommitErr(ctx, err)
	}
	dependents, err = d.removal.Roots.withEditorDocumentDependents(ctx, dependents, d.id, "")
	if err != nil {
		return d.preCommitErr(ctx, err)
	}
	liveDigest, err := dependents.Digest()
	if err != nil {
		return err
	}
	d.dependents, d.digest = dependents, liveDigest
	if dependents.HasAny() {
		if !d.force || strings.TrimSpace(expectedDigest) == "" || strings.TrimSpace(expectedDigest) != liveDigest {
			return d.busyFailure(ctx, dependents, liveDigest, "The project has in-flight dependents.")
		}
	} else if !d.force && !d.removal.MutationGate.MutationDrained(d.id) {
		return d.busyFailure(ctx, dependents, liveDigest, "The project has in-flight work.")
	}
	return nil
}

// stopWork cancels the confirmed dependents, stops background commands and waits
// for admitted project work to drain.
func (d *projectDeletion) stopWork(ctx context.Context, waitForDrain func(context.Context) error) error {
	if d.force && d.dependents.HasAny() {
		if err := d.cancelDependents(ctx); err != nil {
			return err
		}
	}
	running, err := d.removal.Sessions.ProjectControl.RunningProjectBackground(ctx, d.id)
	if err != nil {
		return d.preCommitErr(ctx, err)
	}
	if len(running) > 0 {
		d.gate.RecordWorkStopped()
	}
	if err := d.removal.Sessions.ProjectControl.StopProjectBackground(ctx, d.id); err != nil {
		return d.preCommitErr(ctx, err)
	}
	if d.force {
		return d.preCommitErr(ctx, waitForDrain(ctx))
	}
	if !d.removal.MutationGate.MutationDrained(d.id) {
		return d.busyFailure(ctx, d.dependents, d.digest, "The project has in-flight work.")
	}
	return nil
}

func (d *projectDeletion) cancelDependents(ctx context.Context) error {
	err := d.removal.Sessions.ProjectControl.ForceCancelForProjectDelete(ctx, d.id, d.dependents, projectcontrol.ForceCancelHooks{
		ReadDocuments:      d.readDocuments,
		OnWorkStopped:      d.gate.RecordWorkStopped,
		OnOverlayDiscarded: d.gate.RecordOverlayDiscarded,
	})
	if err == nil {
		return nil
	}
	if d.gate.IsUserCanceled(ctx) {
		return d.cancelFailure()
	}
	var changed *projectcontrol.DependentsChangedError
	if errors.As(err, &changed) {
		refreshedDigest, digestErr := changed.Dependents.Digest()
		if digestErr != nil {
			return digestErr
		}
		return d.busyFailure(ctx, changed.Dependents, refreshedDigest, "The project has in-flight dependents.")
	}
	return &projectremoval.Failure{
		Code:    wire.ApiErrorCodeProjectRemovalFailed,
		Message: d.withStoppedNote(err.Error()),
	}
}

// recheck reads dependents again once the project is drained and watches are suspended,
// so work or documents opened during drain are caught before any chat is retired.
func (d *projectDeletion) recheck(ctx context.Context) (projectcontrol.RootDependents, error) {
	final, err := d.removal.Sessions.ProjectControl.RecheckProjectDependents(ctx, d.id, d.readDocuments)
	if err != nil {
		return projectcontrol.RootDependents{}, d.preCommitErr(ctx, err)
	}
	hasRemainingLiveWork := len(final.Sessions) > 0 ||
		len(final.Workers) > 0 ||
		len(final.BackgroundProcesses) > 0 ||
		len(final.Overlays) > 0
	if projectcontrol.HasUnconfirmedDependents(d.dependents, final) || hasRemainingLiveWork {
		refreshedDigest, digestErr := final.Digest()
		if digestErr != nil {
			return projectcontrol.RootDependents{}, d.preCommitErr(ctx, digestErr)
		}
		return projectcontrol.RootDependents{}, d.busyFailure(ctx, final, refreshedDigest, "The project has in-flight dependents.")
	}
	return final, nil
}

// passPointOfNoReturn atomically locks out user cancel and persists that before any chat is retired.
func (d *projectDeletion) passPointOfNoReturn(ctx context.Context) (context.Context, error) {
	commitCtx, err := d.gate.EnterPointOfNoReturn(ctx)
	if err != nil {
		if errors.Is(err, projectremoval.ErrUserCanceled) || d.gate.IsUserCanceled(ctx) {
			return nil, d.cancelFailure()
		}
		return nil, err
	}
	return commitCtx, nil
}

// cleanUpDeletedProject removes what the deleted project leaves outside the database.
func (s *Removal) cleanUpDeletedProject(
	commitCtx context.Context,
	p *project.Project,
	dependents projectcontrol.RootDependents,
	removedRootPaths []string,
	removeSecretValues func() error,
	report func(wire.ProjectRemovalProgress),
) error {
	secretCleanupErr := s.removeProjectCredentials(commitCtx, p.ID, removeSecretValues)
	report(wire.ProjectRemovalProgress{Phase: "files"})
	s.finishProjectDeletion(commitCtx, p, dependents, removedRootPaths)
	if secretCleanupErr != nil {
		return &projectremoval.Failure{
			Code:    wire.ApiErrorCodeProjectRemovalFailed,
			Message: "Project removed, but some managed secrets could not be deleted: " + secretCleanupErr.Error(),
		}
	}
	return nil
}

// Capture secret references before deleting their rows. The values are
// removed only after the project has been deleted.
func (s *Removal) deleteProjectData(commitCtx context.Context, id string, force bool, report func(wire.ProjectRemovalProgress)) (func() error, error) {
	// Retiring a chat takes its lock, which a turn waiting for this project holds.
	s.MutationGate.RefuseTurns(id)
	if err := s.Sessions.Chats.RetireForProjectDelete(commitCtx, id, func(completed, total int) {
		report(wire.ProjectRemovalProgress{Phase: "chats", Completed: completed, Total: total})
	}); err != nil {
		return nil, err
	}
	mutationCtx := commitCtx
	if force {
		mutationCtx = project.WithForcedLifecycle(mutationCtx)
	}
	removeSecretValues, err := s.ManagedSecrets.ProjectRemoval(commitCtx, id)
	if err != nil {
		return nil, err
	}
	report(wire.ProjectRemovalProgress{Phase: "project_data"})
	if err := s.Registry.Delete(mutationCtx, id); err != nil {
		return nil, err
	}
	return removeSecretValues, nil
}

func (s *Removal) removeProjectCredentials(commitCtx context.Context, id string, removeSecretValues func() error) error {
	if files := s.Sessions.ToolContext.CredentialFiles; files != nil {
		if err := files.ForgetProject(context.WithoutCancel(commitCtx), id); err != nil {
			slog.WarnContext(commitCtx, "remove credential-file evidence after project delete", "project_id", id, "error", err)
		}
	}
	var secretCleanupErr error
	if removeSecretValues != nil {
		if err := removeSecretValues(); err != nil {
			slog.WarnContext(commitCtx, "remove managed secrets after project delete", "project_id", id, "err", err)
			secretCleanupErr = err
		}
	}
	return secretCleanupErr
}

func projectRemovalBusyFailure(
	projectID string,
	dependents projectcontrol.RootDependents,
	digest string,
	message string,
) *projectremoval.Failure {
	return &projectremoval.Failure{
		Code:                wire.ApiErrorCodeRootBusy,
		Details:             dependents.Details(),
		Message:             message,
		Documents:           len(dependents.Documents),
		Sessions:            len(dependents.Sessions),
		Workers:             len(dependents.Workers),
		Overlays:            len(dependents.Overlays),
		DocumentPaths:       dependents.DocumentPaths(),
		SessionTitles:       dependents.SessionTitles(),
		UnreadableWorkers:   dependents.UnreadableWorkers(),
		BackgroundProcesses: dependents.ProjectBackgroundProcesses(projectID),
		DependentsDigest:    digest,
	}
}

func (s *Removal) finishProjectDeletion(ctx context.Context, p *project.Project, dependents projectcontrol.RootDependents, removedRootPaths []string) {
	id := p.ID
	s.Roots.forgetRemovedEditorDocuments(dependents)
	s.sourceViews.InvalidateProjectSourceViews(id)
	s.Roots.releaseUnattachedSourceRoots(ctx, removedRootPaths)
	// Project deletion removes only engine-managed storage.
	if err := project.RemoveDraftScratch(s.DataDir, id); err != nil {
		slog.WarnContext(ctx, "remove project draft scratch", "project_id", id, "err", err)
	}
	for _, root := range p.Roots {
		if err := s.Roots.removeRootCheckpoints(ctx, id, root.Path); err != nil {
			slog.WarnContext(ctx, "remove session checkpoints on project delete", "path", root.Path, "err", err)
		}
	}
	s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventDeleted, &project.Project{ID: id})
}

func (s *Removal) acquireProjectDeletion(ctx context.Context, id string) (func(), func(context.Context) error, error) {
	drain, err := s.MutationGate.BeginDrainingMutation(id)
	if err != nil {
		return nil, nil, err
	}
	release := func() { s.MutationGate.EndMutation(id) }
	if s.sourceWatch.SourceInventory == nil {
		return release, drain, nil
	}
	resume, err := s.sourceWatch.SourceInventory.SuspendInventory(ctx, id)
	finish := func() {
		resume()
		release()
		s.sourceWatch.ScheduleSourceInventory(context.WithoutCancel(ctx), id)
	}
	if err != nil {
		finish()
		return nil, nil, err
	}
	return finish, drain, nil
}

// noteStoppedWork adds to a refusal that the attempt was not without effect.
func noteStoppedWork(message string) string {
	const note = "In-flight work may already have been stopped."
	trimmed := strings.TrimRight(strings.TrimSpace(message), ".")
	if trimmed == "" {
		return note
	}
	return trimmed + ". " + note
}
