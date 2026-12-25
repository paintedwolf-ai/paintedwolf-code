package projectadmin

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// removeRoot detaches a folder from its project. The files in it stay.
func (s *Removal) removeRoot(ctx context.Context, removal projectremoval.Removal) error {
	id, rootID := removal.ProjectID, removal.RootID
	release, waitForDrain, err := s.begin(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	before, err := s.Registry.Get(ctx, id)
	if err != nil {
		return err
	}
	var detached project.Root
	for _, root := range before.Roots {
		if root.ID == rootID {
			detached = root
			break
		}
	}
	dependents, err := s.dependents(ctx, removal)
	if err != nil {
		return err
	}
	resumeCatalog, err := sourcecatalog.Process().Trees.FenceBindings(ctx, id, []string{detached.Path})
	if err != nil {
		return err
	}
	defer resumeCatalog()
	ended, err := s.endDependents(ctx, removal, dependents)
	if err != nil {
		return err
	}
	if err := s.awaitAdmittedTurns(ctx, removal, waitForDrain); err != nil {
		return err
	}
	mutationCtx := ctx
	if removal.Force {
		mutationCtx = project.WithForcedLifecycle(mutationCtx)
	}
	change, err := s.Registry.DetachRoot(mutationCtx, id, rootID)
	if err != nil {
		return err
	}
	s.Roots.finishRootRemoval(ctx, change, detached, dependents, ended)
	return nil
}

func (s *Roots) finishRootRemoval(ctx context.Context, change *project.RootChange, detached project.Root, dependents, ended projectcontrol.RootDependents) {
	id := change.After.ID
	// The folder is gone: a shutdown must not lose what its chats have to hear.
	if err := s.Sessions.ProjectControl.EnqueueRootDetachCanceledKick(context.WithoutCancel(ctx), id, detached.ID, detached.Label, ended); err != nil {
		slog.WarnContext(ctx, "report work ended with a removed folder", "project_id", id, "error", err)
	}
	s.forgetRemovedEditorDocuments(dependents)
	s.sourceViews.InvalidateProjectSourceViews(id)
	_ = s.sourceWatch.RebindProjectWatch(ctx, change.After)
	if files := s.Sessions.ToolContext.CredentialFiles; files != nil {
		if err := files.Await(ctx, tools.CredentialWait{ProjectID: id}); err != nil {
			slog.WarnContext(ctx, "credential-file index update on root detach", "project_id", id, "err", err)
		}
	}
	afterRoots := change.After.SourceRoots()
	s.Sessions.ProjectControl.ReassignSessionsAfterRootDetach(ctx, id, detached.ID, afterRoots)
	s.Sessions.ProjectControl.InvalidateSessionWorkspacePaths(ctx, id)
	s.Sessions.ProjectControl.EnqueueRootsChangedKick(ctx, id, change.Before.SourceRoots(), afterRoots)
	if path := detached.Path; path != "" {
		s.releaseUnattachedSourceRoots(ctx, []string{path})
		if !confine.PathObservationRestricted(path) {
			if removed := s.Sandboxes.reconcileProjectSandboxes(ctx, id, path); removed > 0 {
				slog.InfoContext(ctx, "reconciled stale worker sandboxes on root detach", "project_id", id, "workspace_path", path, "removed", removed)
			}
		}
		s.Settings.Verify.ClearProposal(path)
		// No session can rewind into a folder that its project no longer has.
		if err := s.removeRootCheckpoints(ctx, id, path); err != nil {
			slog.WarnContext(ctx, "remove session checkpoints on root detach", "path", path, "err", err)
		}
	}
	if len(project.ObservationRoots(change.After)) > 0 {
		s.Verification.detectVerifyAsync(ctx, id)
	}
	s.sourceWatch.ScheduleSourceInventory(ctx, id)
	s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, change.After)
}

func (s *Roots) withEditorDocumentDependents(ctx context.Context, dependents projectcontrol.RootDependents, projectID, rootID string) (projectcontrol.RootDependents, error) {
	if s.sourceEditor.EditorDocuments == nil {
		return dependents, nil
	}
	documents, err := s.sourceEditor.EditorDocuments.LifecycleDependents(ctx, projectID, rootID)
	if err != nil {
		return projectcontrol.RootDependents{}, err
	}
	for _, document := range documents {
		dependents.Documents = append(dependents.Documents, projectcontrol.RootDependentDocument{
			DocumentID: document.ID,
			Path:       document.Path,
		})
	}
	return dependents, nil
}

func (s *Roots) forgetRemovedEditorDocuments(dependents projectcontrol.RootDependents) {
	if s.sourceEditor.EditorDocuments == nil || len(dependents.Documents) == 0 {
		return
	}
	ids := make([]string, 0, len(dependents.Documents))
	for _, document := range dependents.Documents {
		ids = append(ids, document.DocumentID)
	}
	s.sourceEditor.EditorDocuments.ForgetRemoved(ids)
}
