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
	release, waitForDrain, err := s.acquireProjectDeletion(ctx, id)
	if err != nil {
		return err
	}
	var resumeWatch func()
	deleted := false
	defer func() {
		if resumeWatch != nil {
			resumeWatch()
		}
		release()
		if resumeWatch != nil && !deleted {
			s.sourceWatch.ScheduleSourceWatch(context.WithoutCancel(ctx), id)
		}
	}()
	p, err := project.GetForRemoval(ctx, s.Registry, id)
	if err != nil {
		return err
	}
	unfenceBg := s.Sessions.ProjectControl.FenceProjectBackground(id)
	defer unfenceBg()
	removedRootPaths := rootPathsOf(p)
	dependents, err := s.Sessions.ProjectControl.ProjectDependents(ctx, id)
	if err != nil {
		return err
	}
	dependents, err = s.Roots.withEditorDocumentDependents(ctx, dependents, id, "")
	if err != nil {
		return err
	}
	liveDigest, err := dependents.Digest()
	if err != nil {
		return err
	}
	if dependents.HasAny() {
		if !force || strings.TrimSpace(expectedDigest) == "" || strings.TrimSpace(expectedDigest) != liveDigest {
			return projectRemovalBusyFailure(id, dependents, liveDigest, "The project has in-flight dependents.")
		}
	} else if !force && !s.MutationGate.MutationDrained(id) {
		return projectRemovalBusyFailure(id, dependents, liveDigest, "The project has in-flight work.")
	}
	resumeCatalog, err := sourcecatalog.Process().Trees.FenceBindings(ctx, id, removedRootPaths)
	if err != nil {
		return err
	}
	defer resumeCatalog()
	if force && dependents.HasAny() {
		if err := s.Sessions.ProjectControl.ForceCancelForProjectDelete(ctx, id, dependents); err != nil {
			var changed *projectcontrol.DependentsChangedError
			if errors.As(err, &changed) {
				refreshed, docErr := s.Roots.withEditorDocumentDependents(ctx, changed.Dependents, id, "")
				if docErr != nil {
					return docErr
				}
				refreshedDigest, digestErr := refreshed.Digest()
				if digestErr != nil {
					return digestErr
				}
				return projectRemovalBusyFailure(id, refreshed, refreshedDigest, "The project has in-flight dependents.")
			}
			return &projectremoval.Failure{
				Code:    projectremoval.FailureCodeProjectRemovalFailed,
				Message: err.Error(),
			}
		}
	}
	if err := s.Sessions.ProjectControl.StopProjectBackground(ctx, id); err != nil {
		return err
	}
	if force {
		if err := waitForDrain(ctx); err != nil {
			if errors.Is(err, context.Canceled) {
				return &projectremoval.Failure{
					Code:    projectremoval.FailureCodeProjectRemovalFailed,
					Message: "Project deletion was canceled.",
				}
			}
			return err
		}
	} else if !s.MutationGate.MutationDrained(id) {
		return projectRemovalBusyFailure(id, dependents, liveDigest, "The project has in-flight work.")
	}
	resumeWatch, err = s.sourceWatch.SuspendProjectWatch(ctx, id)
	if err != nil {
		return err
	}
	// Retiring a chat takes its lock, which a turn waiting for this project holds.
	s.MutationGate.RefuseTurns(id)
	if err := s.Sessions.Chats.RetireForProjectDelete(ctx, id, func(completed, total int) {
		report(wire.ProjectRemovalProgress{Phase: "chats", Completed: completed, Total: total})
	}); err != nil {
		return err
	}
	mutationCtx := ctx
	if force {
		mutationCtx = project.WithForcedLifecycle(mutationCtx)
	}
	removeSecretValues, err := s.ManagedSecrets.ProjectRemoval(ctx, id)
	if err != nil {
		return err
	}
	report(wire.ProjectRemovalProgress{Phase: "project_data"})
	if err := s.Registry.Delete(mutationCtx, id); err != nil {
		return err
	}
	deleted = true
	if files := s.Sessions.ToolContext.CredentialFiles; files != nil {
		if err := files.ForgetProject(context.WithoutCancel(ctx), id); err != nil {
			slog.WarnContext(ctx, "remove credential-file evidence after project delete", "project_id", id, "error", err)
		}
	}
	if removeSecretValues != nil {
		if err := removeSecretValues(); err != nil {
			slog.WarnContext(ctx, "remove managed secrets after project delete", "project_id", id, "err", err)
		}
	}
	report(wire.ProjectRemovalProgress{Phase: "files"})
	s.finishProjectDeletion(ctx, p, dependents, removedRootPaths)
	return nil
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
