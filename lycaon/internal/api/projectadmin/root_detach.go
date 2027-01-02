package projectadmin

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/bgprocess"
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
	if !removal.Force {
		// A request such as a rewind ends by itself and must not lose its folder halfway.
		if err := s.MutationGate.AwaitRequests(ctx, id); err != nil {
			return err
		}
	}
	before, err := project.GetForRemoval(ctx, s.Registry, id)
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
	allowCommands := s.Sessions.ProjectControl.FenceRootBackground(id, bgprocess.Folder{RootID: detached.ID, Dir: detached.Path})
	defer allowCommands()
	confirmed, err := s.dependents(ctx, removal)
	if err != nil {
		return err
	}
	resumeCatalog, err := sourcecatalog.Process().Trees.FenceBindings(ctx, id, []string{detached.Path})
	if err != nil {
		return err
	}
	defer resumeCatalog()
	ended, err := s.endDependents(ctx, removal, confirmed)
	if err != nil {
		return err
	}
	if err := s.awaitAdmittedTurns(ctx, removal); err != nil {
		return err
	}
	dependents, err := s.recheck(ctx, removal, confirmed)
	if err != nil {
		return err
	}
	if ctx, err = removal.Gate.EnterPointOfNoReturn(ctx); err != nil {
		return err
	}
	mutationCtx := ctx
	if removal.Force {
		mutationCtx = project.WithForcedLifecycle(mutationCtx)
	}
	chats, err := s.Sessions.ProjectControl.ChatsToTell(ctx, id, ended)
	if err != nil {
		return err
	}
	owed := projectremoval.FollowUp{
		Label: detached.Label, Chats: chats, Folders: projectremoval.FoldersOf(before.SourceRoots()),
		WorkEnded: len(ended.Workers) > 0 || len(ended.Overlays) > 0,
	}
	if detached.Path != "" {
		owed.Paths = []string{detached.Path}
	}
	if err := removal.Owes(owed); err != nil {
		return err
	}
	change, err := s.Registry.DetachRoot(mutationCtx, id, rootID)
	if err != nil {
		return err
	}
	s.Roots.finishRootRemoval(ctx, change, detached, dependents)
	return nil
}

func (s *Roots) finishRootRemoval(ctx context.Context, change *project.RootChange, detached project.Root, dependents projectcontrol.RootDependents) {
	id := change.After.ID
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
	s.Sessions.ProjectControl.QueueFolderRemoval(ctx, id, change.Before.SourceRoots(), afterRoots)
	if path := detached.Path; path != "" {
		s.releaseUnattachedSourceRoots(ctx, []string{path})
		if !confine.PathObservationRestricted(path) {
			if removed := s.Sandboxes.reconcileProjectSandboxes(ctx, id, path); removed > 0 {
				slog.InfoContext(ctx, "reconciled stale worker sandboxes on root detach", "project_id", id, "workspace_path", path, "removed", removed)
			}
		}
		s.Settings.Verify.ClearProposal(path)
	}
	if len(project.ObservationRoots(change.After)) > 0 {
		s.Verification.detectVerifyAsync(ctx, id)
	}
	s.sourceWatch.ScheduleSourceInventory(ctx, id)
	s.Projects.publishProjectLifecycleEvent(ctx, wire.ProjectEventUpdated, change.After)
}

func (s *Roots) openEditorDocuments(ctx context.Context, projectID, rootID string) ([]projectcontrol.RootDependentDocument, error) {
	if s.sourceEditor.EditorDocuments == nil {
		return nil, nil
	}
	documents, err := s.sourceEditor.EditorDocuments.LifecycleDependents(ctx, projectID, rootID)
	if err != nil {
		return nil, err
	}
	open := make([]projectcontrol.RootDependentDocument, 0, len(documents))
	for _, document := range documents {
		open = append(open, projectcontrol.RootDependentDocument{DocumentID: document.ID, Path: document.Path})
	}
	return open, nil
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
