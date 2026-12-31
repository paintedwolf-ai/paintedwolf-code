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

func (s *Removal) deleteProject(ctx context.Context, id string, force bool, expectedDigest string, report func(wire.ProjectRemovalProgress)) error {
	gate := projectremoval.CancelGateFromContext(ctx)
	cancelFailure := func() error {
		return &projectremoval.Failure{
			Code:    wire.ApiErrorCodeProjectRemovalCanceled,
			Message: gate.CanceledMessage(),
		}
	}
	wrapPreCommitErr := func(err error) error {
		if err != nil && gate.IsUserCanceled(ctx) {
			return cancelFailure()
		}
		return err
	}
	withStoppedNote := func(message string) string {
		if !gate.WorkMayHaveBeenStopped() {
			return message
		}
		return noteStoppedWork(message)
	}
	busyFailure := func(deps projectcontrol.RootDependents, digest, message string) error {
		if gate.IsUserCanceled(ctx) {
			return cancelFailure()
		}
		return projectRemovalBusyFailure(id, deps, digest, withStoppedNote(message))
	}
	readDocuments := func(readCtx context.Context) ([]projectcontrol.RootDependentDocument, error) {
		withDocs, docErr := s.Roots.withEditorDocumentDependents(readCtx, projectcontrol.RootDependents{}, id, "")
		if docErr != nil {
			return nil, docErr
		}
		return withDocs.Documents, nil
	}
	if gate.IsUserCanceled(ctx) {
		return cancelFailure()
	}
	release, waitForDrain, err := s.acquireProjectDeletion(ctx, id)
	if err != nil {
		return wrapPreCommitErr(err)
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
		return wrapPreCommitErr(err)
	}
	unfenceBg := s.Sessions.ProjectControl.FenceProjectBackground(id)
	defer unfenceBg()
	removedRootPaths := rootPathsOf(p)
	dependents, err := s.Sessions.ProjectControl.ProjectDependents(ctx, id)
	if err != nil {
		return wrapPreCommitErr(err)
	}
	dependents, err = s.Roots.withEditorDocumentDependents(ctx, dependents, id, "")
	if err != nil {
		return wrapPreCommitErr(err)
	}
	liveDigest, err := dependents.Digest()
	if err != nil {
		return err
	}
	if dependents.HasAny() {
		if !force || strings.TrimSpace(expectedDigest) == "" || strings.TrimSpace(expectedDigest) != liveDigest {
			return busyFailure(dependents, liveDigest, "The project has in-flight dependents.")
		}
	} else if !force && !s.MutationGate.MutationDrained(id) {
		return busyFailure(dependents, liveDigest, "The project has in-flight work.")
	}
	resumeCatalog, err := sourcecatalog.Process().Trees.FenceBindings(ctx, id, removedRootPaths)
	if err != nil {
		return wrapPreCommitErr(err)
	}
	defer resumeCatalog()
	if force && dependents.HasAny() {
		hooks := projectcontrol.ForceCancelHooks{
			ReadDocuments:      readDocuments,
			OnWorkStopped:      gate.RecordWorkStopped,
			OnOverlayDiscarded: gate.RecordOverlayDiscarded,
		}
		if err := s.Sessions.ProjectControl.ForceCancelForProjectDelete(ctx, id, dependents, hooks); err != nil {
			if gate.IsUserCanceled(ctx) {
				return cancelFailure()
			}
			var changed *projectcontrol.DependentsChangedError
			if errors.As(err, &changed) {
				refreshedDigest, digestErr := changed.Dependents.Digest()
				if digestErr != nil {
					return digestErr
				}
				return busyFailure(changed.Dependents, refreshedDigest, "The project has in-flight dependents.")
			}
			return &projectremoval.Failure{
				Code:    wire.ApiErrorCodeProjectRemovalFailed,
				Message: withStoppedNote(err.Error()),
			}
		}
	}
	running, err := s.Sessions.ProjectControl.RunningProjectBackground(ctx, id)
	if err != nil {
		return wrapPreCommitErr(err)
	}
	if len(running) > 0 {
		gate.RecordWorkStopped()
	}
	if err := s.Sessions.ProjectControl.StopProjectBackground(ctx, id); err != nil {
		return wrapPreCommitErr(err)
	}
	if force {
		if err := waitForDrain(ctx); err != nil {
			return wrapPreCommitErr(err)
		}
	} else if !s.MutationGate.MutationDrained(id) {
		return busyFailure(dependents, liveDigest, "The project has in-flight work.")
	}
	resumeWatch, err = s.sourceWatch.SuspendProjectWatch(ctx, id)
	if err != nil {
		return wrapPreCommitErr(err)
	}
	// Recheck dependents once the project is drained and watches are suspended,
	// so work or documents opened during drain are caught before any chat is retired.
	finalDependents, err := s.Sessions.ProjectControl.RecheckProjectDependents(ctx, id, readDocuments)
	if err != nil {
		return wrapPreCommitErr(err)
	}
	hasRemainingLiveWork := len(finalDependents.Sessions) > 0 ||
		len(finalDependents.Workers) > 0 ||
		len(finalDependents.BackgroundProcesses) > 0 ||
		len(finalDependents.Overlays) > 0
	if projectcontrol.HasUnconfirmedDependents(dependents, finalDependents) || hasRemainingLiveWork {
		refreshedDigest, digestErr := finalDependents.Digest()
		if digestErr != nil {
			return wrapPreCommitErr(digestErr)
		}
		return busyFailure(finalDependents, refreshedDigest, "The project has in-flight dependents.")
	}
	// Point of no return: atomically lock out user cancel and persist before retiring any chat.
	commitCtx, err := gate.EnterPointOfNoReturn(ctx)
	if err != nil {
		if errors.Is(err, projectremoval.ErrUserCanceled) || gate.IsUserCanceled(ctx) {
			return cancelFailure()
		}
		return err
	}
	removeSecretValues, err := s.deleteProjectData(commitCtx, id, force, report)
	if err != nil {
		return err
	}
	deleted = true
	secretCleanupErr := s.removeProjectCredentials(commitCtx, id, removeSecretValues)
	report(wire.ProjectRemovalProgress{Phase: "files"})
	s.finishProjectDeletion(commitCtx, p, finalDependents, removedRootPaths)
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
