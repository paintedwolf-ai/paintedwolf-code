package projectadmin

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// deleteProject deletes a project with its chats. While work is left that would
// refuse the deletion, the chats stay too.
func (s *Removal) deleteProject(ctx context.Context, removal projectremoval.Removal) error {
	id := removal.ProjectID
	p, err := project.GetForRemoval(ctx, s.Registry, id)
	if err != nil {
		return err
	}
	removedRootPaths := rootPathsOf(p)
	allowCommands := s.Sessions.ProjectControl.FenceProjectBackground(id)
	defer allowCommands()
	confirmed, err := s.dependents(ctx, removal)
	if err != nil {
		return err
	}
	resumeCatalog, err := sourcecatalog.Process().Trees.FenceBindings(ctx, id, removedRootPaths)
	if err != nil {
		return err
	}
	defer resumeCatalog()
	if _, err := s.endDependents(ctx, removal, confirmed); err != nil {
		return err
	}
	if err := s.Sessions.ProjectControl.StopProjectBackground(ctx, id); err != nil {
		return err
	}
	if err := s.awaitAdmittedTurns(ctx, removal); err != nil {
		return err
	}
	resumeWatch, err := s.sourceWatch.SuspendProjectWatch(ctx, id)
	defer resumeWatch()
	// A project that stays is watched again.
	removal.Released(func() { s.sourceWatch.ScheduleSourceWatchIfActive(context.WithoutCancel(ctx), id) })
	if err != nil {
		return err
	}
	dependents, err := s.recheck(ctx, removal, confirmed)
	if err != nil {
		return err
	}
	if ctx, err = removal.Gate.EnterPointOfNoReturn(ctx); err != nil {
		return err
	}
	// Retiring a chat takes its lock, which a turn waiting for this project holds.
	s.MutationGate.RefuseTurns(id)
	if err := s.Sessions.Chats.RetireForProjectDelete(ctx, id, func(completed, total int) {
		removal.Progress(wire.ProjectRemovalProgress{Phase: "chats", Completed: completed, Total: total})
	}); err != nil {
		return err
	}
	mutationCtx := ctx
	if removal.Force {
		mutationCtx = project.WithForcedLifecycle(mutationCtx)
	}
	removeSecretValues, err := s.ManagedSecrets.ProjectRemoval(ctx, id)
	if err != nil {
		return err
	}
	if err := removal.Owes(projectremoval.FollowUp{Paths: removedRootPaths}); err != nil {
		return err
	}
	removal.Progress(wire.ProjectRemovalProgress{Phase: "project_data"})
	if err := s.Registry.Delete(mutationCtx, id); err != nil {
		return err
	}
	if files := s.Sessions.ToolContext.CredentialFiles; files != nil {
		if err := files.ForgetProject(context.WithoutCancel(ctx), id); err != nil {
			slog.WarnContext(ctx, "remove credential-file evidence after project delete", "project_id", id, "error", err)
		}
	}
	var secretsErr error
	if removeSecretValues != nil {
		secretsErr = removeSecretValues()
	}
	removal.Progress(wire.ProjectRemovalProgress{Phase: "files"})
	s.finishProjectDeletion(ctx, id, dependents, removedRootPaths)
	if secretsErr != nil {
		slog.WarnContext(ctx, "remove managed secrets after project delete", "project_id", id, "err", secretsErr)
		return &projectremoval.Failure{
			Code:    wire.ApiErrorCodeProjectRemovalFailed,
			Message: "The project was deleted, but some managed secrets could not be: " + secretsErr.Error(),
		}
	}
	return nil
}

func (s *Removal) finishProjectDeletion(ctx context.Context, id string, dependents projectcontrol.RootDependents, removedRootPaths []string) {
	s.Roots.forgetRemovedEditorDocuments(dependents)
	s.sourceViews.InvalidateProjectSourceViews(id)
	s.Roots.releaseUnattachedSourceRoots(ctx, removedRootPaths)
	s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventDeleted, &project.Project{ID: id})
}
