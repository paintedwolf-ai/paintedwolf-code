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
	release, waitForDrain, err := s.begin(ctx, id)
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
	removedRootPaths := rootPathsOf(p)
	dependents, err := s.dependents(ctx, removal)
	if err != nil {
		return err
	}
	resumeCatalog, err := sourcecatalog.Process().Trees.FenceBindings(ctx, id, removedRootPaths)
	if err != nil {
		return err
	}
	defer resumeCatalog()
	if _, err := s.endDependents(ctx, removal, dependents); err != nil {
		return err
	}
	if err := s.Sessions.ProjectControl.StopProjectBackground(ctx, id); err != nil {
		return err
	}
	if err := s.awaitAdmittedTurns(ctx, removal, waitForDrain); err != nil {
		return err
	}
	resumeWatch, err = s.sourceWatch.SuspendProjectWatch(ctx, id)
	if err != nil {
		return err
	}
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
	removal.Progress(wire.ProjectRemovalProgress{Phase: "project_data"})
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
	removal.Progress(wire.ProjectRemovalProgress{Phase: "files"})
	s.finishProjectDeletion(ctx, p, dependents, removedRootPaths)
	return nil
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
