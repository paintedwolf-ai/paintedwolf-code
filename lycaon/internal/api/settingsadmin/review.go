package settingsadmin

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) HandleGetReview(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	snap, err := s.Service.Review.Snapshot(scope, ref.Dir)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	s.writeReview(w, r, scope, ref, snap)
}

func (s *Handler) writeReview(w http.ResponseWriter, r *http.Request, scope llm.SettingsScope, ref settings.ProjectRef, snap settings.ReviewSnapshot) {
	skips, err := s.reviewSkips(r, scope, ref)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, settings.ReviewSnapshotToDTO(
		wire.SettingsScope(string(scope)),
		snap,
		skips,
	))
}

func (s *Handler) reviewSkips(r *http.Request, scope llm.SettingsScope, ref settings.ProjectRef) ([]wire.ContentReviewSkip, error) {
	if scope != llm.SettingsScopeProject || s.ReviewSkips == nil {
		return nil, nil
	}
	skips, err := s.ReviewSkips.List(r.Context(), ref.ID, time.Now())
	if err != nil || len(skips) == 0 {
		return nil, err
	}
	proj, err := s.Projects.Get(r.Context(), ref.ID)
	if err != nil {
		return nil, err
	}
	roots := proj.SourceRoots()
	out := make([]wire.ContentReviewSkip, 0, len(skips))
	for _, skip := range skips {
		out = append(out, wire.ContentReviewSkip{
			ID: skip.ID, Path: projectroot.DisplayPath(roots, "", skip.RootID, skip.Path),
		})
	}
	return out, nil
}

// HandleDeleteReviewSkip lets the edits of one skipped file ask again.
func (s *Handler) HandleDeleteReviewSkip(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	if err == nil && scope != llm.SettingsScopeProject {
		err = requestscope.ErrProjectRequired
	}
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	if err := s.ReviewSkips.Remove(r.Context(), ref.ID, chi.URLParam(r, "skip_id")); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaReview, string(scope), ref.Dir, "updated")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Handler) HandleUpdateReview(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	projectDir := ref.Dir
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	var raw map[string]any
	var req wire.UpdateReviewSettingsRequest
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	snapBefore, err := s.Service.Review.Snapshot(scope, projectDir)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	cfg := snapBefore.Owned
	if _, ok := raw["review_paths"]; ok {
		if raw["review_paths"] == nil {
			cfg.ReviewPaths = nil
		} else {
			cfg = settings.ReviewFromDTO(req)
		}
	}
	snapAfter, err := s.Service.Review.PutScoped(scope, projectDir, cfg, req.ExpectedRevision)
	if err != nil {
		if ProjectSettingsWriteError(s.responses, w, err) {
			return
		}
		if errors.Is(err, settings.ErrReviewRevisionConflict) {
			s.responses.Fail(w, wire.ApiErrorCodeSourceWriteConflict, "review settings changed after they were loaded")
			return
		}
		s.responses.SettingsSaveError(w, r, err)
		return
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaReview, string(scope), projectDir, "updated")
	s.writeReview(w, r, scope, ref, snapAfter)
}
