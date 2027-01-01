package projectadmin

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Roots) HandleDetachProjectRoot(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	rootID := strings.TrimSpace(chi.URLParam(r, "root_id"))
	force, ok := s.Projects.queryForce(w, r)
	if !ok {
		return
	}
	expectedDigest, hasDigest, ok := s.Projects.queryDependentsDigest(w, r)
	if !ok {
		return
	}
	if _, ok := s.Projects.requireProject(w, r, id); !ok {
		return
	}
	release, waitForDrain := s.beginDestructiveProjectMutation(w, r, id)
	if release == nil {
		return
	}
	defer release()
	if !force {
		// A request such as a rewind ends by itself and must not lose its folder halfway.
		if err := s.MutationGate.AwaitRequests(r.Context(), id); err != nil {
			s.responses.FailReason(w, wire.ApiErrorCodeProjectBusy, fmt.Sprintf("could not wait for project work to finish: %v", err))
			return
		}
	}
	before, err := s.Registry.Get(r.Context(), id)
	if err != nil {
		s.responses.ProjectLookupError(w, r, err)
		return
	}
	detachedPath := ""
	for _, root := range before.Roots {
		if root.ID == rootID {
			detachedPath = root.Path
			break
		}
	}
	unfenceBg := s.Sessions.ProjectControl.FenceRootBackground(id, bgprocess.Folder{RootID: rootID, Dir: detachedPath})
	defer unfenceBg()
	dependents, err := s.Sessions.ProjectControl.RootDependents(r.Context(), id, rootID)
	if err != nil {
		s.responses.ProjectRegistryError(w, r, err)
		return
	}
	dependents, err = s.withEditorDocumentDependents(r.Context(), dependents, id, rootID)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	if dependents.HasAny() {
		if !force {
			s.Projects.writeRootBusy(w, dependents)
			return
		}
		liveDigest, err := dependents.Digest()
		if err != nil {
			s.responses.InternalError(w, r, err)
			return
		}
		if !hasDigest || expectedDigest != liveDigest {
			s.Projects.writeRootBusy(w, dependents)
			return
		}
	}
	resumeCatalog, err := sourcecatalog.Process().Trees.FenceBindings(r.Context(), id, []string{detachedPath})
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	defer resumeCatalog()
	if force && dependents.HasAny() {
		hooks := projectcontrol.ForceCancelHooks{
			ReadDocuments: func(readCtx context.Context) ([]projectcontrol.RootDependentDocument, error) {
				withDocs, docErr := s.withEditorDocumentDependents(readCtx, projectcontrol.RootDependents{}, id, rootID)
				if docErr != nil {
					return nil, docErr
				}
				return withDocs.Documents, nil
			},
		}
		if err := s.Sessions.ProjectControl.ForceCancelForRootDetach(r.Context(), id, rootID, dependents, detachedPath, hooks); err != nil {
			var changed *projectcontrol.DependentsChangedError
			if errors.As(err, &changed) {
				s.Projects.writeRootBusy(w, changed.Dependents)
				return
			}
			var stopErr *projectcontrol.ForceStopError
			if errors.As(err, &stopErr) {
				s.responses.FailReason(w, wire.ApiErrorCodeProjectBusy, stopErr.Error())
				return
			}
			s.responses.InternalError(w, r, err)
			return
		}
	}
	if force {
		if err := waitForDrain(r.Context()); err != nil {
			s.responses.FailReason(w, wire.ApiErrorCodeProjectBusy, fmt.Sprintf("could not wait for project work to finish: %v", err))
			return
		}
	} else if !s.MutationGate.MutationDrained(id) {
		s.responses.Fail(w, wire.ApiErrorCodeProjectBusy, "project has in-flight work")
		return
	}
	mutationCtx := r.Context()
	if force {
		mutationCtx = project.WithForcedLifecycle(mutationCtx)
	}
	change, err := s.Registry.DetachRoot(mutationCtx, id, rootID)
	if err != nil {
		s.responses.ProjectRegistryError(w, r, err)
		return
	}
	s.forgetRemovedEditorDocuments(dependents)
	s.sourceViews.InvalidateProjectSourceViews(id)
	_ = s.sourceWatch.RebindProjectWatch(r.Context(), change.After)
	if files := s.Sessions.ToolContext.CredentialFiles; files != nil {
		if err := files.Await(r.Context(), tools.CredentialWait{ProjectID: id}); err != nil {
			slog.WarnContext(r.Context(), "credential-file index update on root detach", "project_id", id, "err", err)
		}
	}
	afterRoots := change.After.SourceRoots()
	s.Sessions.ProjectControl.ReassignSessionsAfterRootDetach(r.Context(), id, rootID, afterRoots)
	s.Sessions.ProjectControl.EnqueueRootsChangedKick(r.Context(), id, change.Before.SourceRoots(), afterRoots)
	if detachedPath != "" {
		s.releaseUnattachedSourceRoots(r.Context(), []string{detachedPath})
		if !confine.PathObservationRestricted(detachedPath) {
			if removed := s.Sandboxes.reconcileProjectSandboxes(r.Context(), id, detachedPath); removed > 0 {
				slog.InfoContext(r.Context(), "reconciled stale worker sandboxes on root detach", "project_id", id, "workspace_path", detachedPath, "removed", removed)
			}
		}
		s.Settings.Verify.ClearProposal(detachedPath)
		// No session can rewind into a folder that its project no longer has.
		if err := s.removeRootCheckpoints(r.Context(), id, detachedPath); err != nil {
			slog.WarnContext(r.Context(), "remove session checkpoints on root detach", "path", detachedPath, "err", err)
		}
	}
	if len(project.ObservationRoots(change.After)) > 0 {
		s.Verification.detectVerifyAsync(r.Context(), id)
	}
	s.sourceWatch.ScheduleSourceInventory(r.Context(), id)
	s.Projects.publishProjectLifecycleEvent(r.Context(), wire.ProjectEventUpdated, change.After)
	w.WriteHeader(http.StatusNoContent)
}

//nolint:contextcheck // Inventory resumes under the server lifetime after mutation cleanup.
func (s *Roots) beginDestructiveProjectMutation(w http.ResponseWriter, r *http.Request, projectID string) (func(), func(context.Context) error) {
	release, drain := s.Projects.beginDrainingProjectMutation(w, r, projectID)
	if release == nil || s.sourceWatch.SourceInventory == nil {
		return release, drain
	}
	resume, err := s.sourceWatch.SourceInventory.SuspendInventory(r.Context(), projectID)
	finish := func() {
		resume()
		release()
		// A surviving project resumes with its current root composition.
		s.sourceWatch.ScheduleSourceInventory(s.background.Context(), projectID)
	}
	if err != nil {
		finish()
		s.responses.InternalError(w, r, err)
		return nil, nil
	}
	return finish, drain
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
