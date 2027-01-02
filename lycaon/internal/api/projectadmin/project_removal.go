package projectadmin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/projectremoval"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// InitProjectRemoval builds the removal owner around this handler's delete
// path. It captures s, so call it once the handler is at its final address.
func (s *Removal) InitProjectRemoval() {
	s.Owner = &projectremoval.Owner{
		Run: s.background.Go, Projects: s.Registry, Store: projectremoval.NewStore(s.Database),
		Hold: s.hold, Delete: s.remove, Tell: s.tell, CleanUp: s.cleanUp,
		Extensions: s.Extensions.Owner,
		Managed:    projectremoval.ManagedFiles{DataDir: s.DataDir, Projects: s.Registry},
		SuggestionsApply: func(p project.Project) bool {
			return s.Settings.TrustSurfaces.Applies(projectcontrib.SurfaceExtensionSuggestions, p)
		},
	}
	s.Sessions.Runner.SetOwedNotices(s.Owner.TellChat)
}

// ResumeRemovals tells the chats that removals still owe a notice, before any
// turn of theirs starts, and settles the rest beside the start. Neither a chat
// that cannot be told nor a removal that cannot be settled holds up serving.
func (s *Removal) ResumeRemovals(ctx context.Context) error {
	err := s.Owner.TellAll(ctx, func(projectID string) (func(), error) {
		if err := s.MutationGate.BeginMutation(projectID); err != nil {
			return nil, err
		}
		return func() { s.MutationGate.EndMutation(projectID) }, nil
	})
	if err != nil {
		slog.ErrorContext(ctx, "tell chats of removed folders", "err", err)
	}
	s.background.Go(s.background.Context(), func(ctx context.Context) {
		if err := s.Owner.Recover(ctx); err != nil {
			slog.ErrorContext(ctx, "recover interrupted project removals", "err", err)
		}
	})
	return nil
}

func (s *Removal) HandleAssessProjectRemoval(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "id")
	result, err := s.Owner.Assess(r.Context(), projectID)
	if err != nil {
		s.writeRemovalLookupError(w, r, err)
		return
	}
	result.BackgroundProcessesState = wire.ProjectRemovalCheckStateUnknown
	if s.Sessions != nil && s.Sessions.ProjectControl != nil {
		procs, err := s.Sessions.ProjectControl.RunningProjectBackground(r.Context(), projectID)
		if err != nil {
			slog.WarnContext(r.Context(), "read running commands for project removal", "project_id", projectID, "err", err)
		} else {
			result.BackgroundProcesses, result.BackgroundProcessesState = procs, wire.ProjectRemovalCheckStateChecked
		}
	}
	httpio.WriteJSON(w, http.StatusOK, result)
}

func (s *Removal) HandleCreateProjectRemoval(w http.ResponseWriter, r *http.Request) {
	var req wire.ProjectRemovalRequest
	var raw map[string]json.RawMessage
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if _, err := uuid.Parse(req.OperationID); err != nil {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "The operation_id must be a UUID.")
		return
	}
	if !namesFolderOrOmitsIt(raw, req.RootID) {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "The root_id must be the UUID of a folder. Leave the field out to delete the project.")
		return
	}
	if !namesDigestOrOmitsIt(raw, req.DependentsDigest) {
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "dependents_digest must not be empty.")
		return
	}
	result, err := s.Owner.Remove(r.Context(), chi.URLParam(r, "id"), req)
	if err != nil {
		s.writeRemovalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusAccepted, result)
}

// namesFolderOrOmitsIt reports whether a folder field that is present names a
// folder. Read as absent, an empty one would delete the whole project. Field
// names match as the decoder matches them, whatever their case.
func namesFolderOrOmitsIt(raw map[string]json.RawMessage, rootID string) bool {
	for name := range raw {
		if strings.EqualFold(name, "root_id") {
			_, err := uuid.Parse(rootID)
			return err == nil
		}
	}
	return true
}

func namesDigestOrOmitsIt(raw map[string]json.RawMessage, digest string) bool {
	for name := range raw {
		if strings.EqualFold(name, "dependents_digest") {
			return strings.TrimSpace(digest) != ""
		}
	}
	return true
}

// HandleGetProjectRemoval reads a removal after its project is gone, so the
// project is checked only when no operation answers: an unknown project wins
// over an unknown operation.
func (s *Removal) HandleGetProjectRemoval(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "id")
	result, err := s.Owner.Result(r.Context(), projectID, chi.URLParam(r, "operation_id"))
	if errors.Is(err, projectremoval.ErrOperationNotFound) {
		if _, ok := s.Projects.requireProject(w, r, projectID); !ok {
			return
		}
	}
	if err != nil {
		s.writeRemovalLookupError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, result)
}

// HandleCancelProjectRemoval cancels an in-flight removal before the point of no return.
func (s *Removal) HandleCancelProjectRemoval(w http.ResponseWriter, r *http.Request) {
	projectID := chi.URLParam(r, "id")
	result, err := s.Owner.Cancel(r.Context(), projectID, chi.URLParam(r, "operation_id"))
	if errors.Is(err, projectremoval.ErrCancelTooLate) {
		s.responses.FailReason(w, wire.ApiErrorCodeProjectBusy, "This removal has already started and can no longer be canceled.")
		return
	}
	if errors.Is(err, projectremoval.ErrAlreadyFinished) {
		s.responses.FailReason(w, wire.ApiErrorCodeProjectBusy, "This removal has already ended.")
		return
	}
	if errors.Is(err, projectremoval.ErrOperationNotFound) {
		if _, ok := s.Projects.requireProject(w, r, projectID); !ok {
			return
		}
	}
	if err != nil {
		s.writeRemovalLookupError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusAccepted, result)
}

// writeRemovalLookupError answers a failed read of a project's removal
// assessment or operation.
func (s *Removal) writeRemovalLookupError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, projectremoval.ErrOperationNotFound) {
		s.responses.Fail(w, wire.ApiErrorCodeProjectRemovalNotFound, "Project removal operation not found.")
		return
	}
	s.responses.ProjectLookupError(w, r, err)
}

func (s *Removal) writeRemovalError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, projectremoval.ErrAssessmentChanged):
		s.responses.Fail(w, wire.ApiErrorCodeProjectRemovalAssessmentChanged, "Project removal evidence changed. Review it again.")
	case errors.Is(err, projectremoval.ErrInvalidSelection):
		s.responses.Fail(w, wire.ApiErrorCodeInvalidRequest, "Only extensions assessed as eligible may be selected.")
	case errors.Is(err, projectremoval.ErrOperationConflict):
		s.responses.Fail(w, wire.ApiErrorCodeIdempotencyConflict, "This operation id was already used for another removal request.")
	case errors.Is(err, projectremoval.ErrOperationNotFound):
		s.responses.Fail(w, wire.ApiErrorCodeProjectRemovalNotFound, "Project removal operation not found.")
	default:
		s.responses.ProjectRegistryError(w, r, err)
	}
}
