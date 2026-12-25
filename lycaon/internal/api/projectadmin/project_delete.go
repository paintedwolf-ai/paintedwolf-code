package projectadmin

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"log/slog"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// deleteProject deletes a project with its chats. While work is left that would
// refuse the deletion, the chats stay too.
func (s *Removal) deleteProject(ctx context.Context, id string, force bool, report func(wire.ProjectRemovalProgress)) (projectremoval.Outcome, error) {
	var outcome projectremoval.Outcome
	release, waitForDrain, err := s.acquireProjectDeletion(ctx, id)
	if err != nil {
		return outcome, err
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
		return outcome, err
	}
	removedRootPaths := rootPathsOf(p)
	dependents, err := s.Sessions.ProjectControl.ProjectDependents(ctx, id)
	if err != nil {
		return outcome, err
	}
	dependents, err = s.Roots.withEditorDocumentDependents(ctx, dependents, id, "")
	if err != nil {
		return outcome, err
	}
	if dependents.HasAny() && !force {
		return outcome, s.stillInUse(ctx, id, projectcontrol.StillInUseError{Dependents: dependents})
	}
	resumeCatalog, err := sourcecatalog.Process().Trees.FenceBindings(ctx, id, removedRootPaths)
	if err != nil {
		return outcome, err
	}
	defer resumeCatalog()
	if force && dependents.HasAny() {
		ended, err := s.Sessions.ProjectControl.ForceCancelForProjectDelete(ctx, id, dependents)
		if left, ok := errors.AsType[*projectcontrol.StillInUseError](err); ok {
			slog.WarnContext(ctx, "project kept after a forced deletion", "project_id", id, "error", err)
			left.Dependents.Documents = dependents.Documents
			return outcome, s.stillInUse(ctx, id, *left)
		}
		if err != nil {
			return outcome, err
		}
		outcome.MergedFiles = ended.MergedFiles()
	}
	if err := s.Sessions.ProjectControl.StopProjectBackground(ctx, id); err != nil {
		return outcome, err
	}
	if force {
		if err := waitForDrain(ctx); err != nil {
			return outcome, err
		}
	} else if !s.MutationGate.MutationDrained(id) {
		return outcome, project.ErrProjectBusy
	}
	resumeWatch, err = s.sourceWatch.SuspendProjectWatch(ctx, id)
	if err != nil {
		return outcome, err
	}
	// Retiring a chat takes its lock, which a turn waiting for this project holds.
	s.MutationGate.RefuseTurns(id)
	if err := s.Sessions.Chats.RetireForProjectDelete(ctx, id, func(completed, total int) {
		report(wire.ProjectRemovalProgress{Phase: "chats", Completed: completed, Total: total})
	}); err != nil {
		return outcome, err
	}
	mutationCtx := ctx
	if force {
		mutationCtx = project.WithForcedLifecycle(mutationCtx)
	}
	removeSecretValues, err := s.ManagedSecrets.ProjectRemoval(ctx, id)
	if err != nil {
		return outcome, err
	}
	report(wire.ProjectRemovalProgress{Phase: "project_data"})
	if err := s.Registry.Delete(mutationCtx, id); err != nil {
		return outcome, err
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
	return outcome, nil
}

func (s *Removal) stillInUse(ctx context.Context, id string, left projectcontrol.StillInUseError) error {
	dependents := left.Dependents
	commands, err := s.Sessions.ProjectControl.RunningProjectBackground(ctx, id)
	if err != nil {
		return err
	}
	return &projectremoval.Failure{Code: wire.ApiErrorCodeRootBusy, Details: dependents.Details(), Message: "The project has in-flight dependents.", Documents: len(dependents.Documents), Sessions: len(dependents.Sessions), Workers: len(dependents.Workers), Overlays: len(dependents.Overlays), MergedFiles: left.MergedFiles(), BackgroundProcesses: commands}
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
