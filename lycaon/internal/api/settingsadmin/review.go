package settingsadmin

import (
	"errors"
	"net/http"
	"time"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/settings"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) HandleGetReview(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	projectDir := ref.Dir
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	snap, err := s.Service.Review.Snapshot(scope, projectDir)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, settings.ReviewSnapshotToDTO(
		wire.SettingsScope(string(scope)),
		snap,
	))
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
	if err := s.Service.Review.PutScoped(scope, projectDir, cfg, req.ExpectedRevision); err != nil {
		if ProjectSettingsWriteError(s.responses, w, err) {
			return
		}
		if errors.Is(err, settings.ErrReviewRevisionConflict) {
			s.responses.Fail(w, wire.ApiErrorCodeSourceWriteConflict, "review settings changed after they were loaded")
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaReview, string(scope), projectDir, "updated")
	snapAfter, err := s.Service.Review.Snapshot(scope, projectDir)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, settings.ReviewSnapshotToDTO(
		wire.SettingsScope(string(scope)),
		snapAfter,
	))
}

func (s *Handler) HandleSkipReviewPath(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	projectDir := ref.Dir
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	var req wire.SkipReviewPathRequest
	if err := httpio.DecodeJSON(w, r, &req); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if err := s.Service.Review.SkipPath(
		scope,
		projectDir,
		req.Tool,
		req.Path,
		settings.ReviewPathSkipMode(req.Mode),
		time.Now().UTC(),
	); err != nil {
		if ProjectSettingsWriteError(s.responses, w, err) {
			return
		}
		if errors.Is(err, settings.ErrReviewPathSkipInvalid) || errors.Is(err, settings.ErrReviewPathSkipUnsafe) {
			s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{
				"field":  "path",
				"reason": err.Error(),
			}, err.Error())
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaReview, string(scope), projectDir, "updated")
	snapAfter, err := s.Service.Review.Snapshot(scope, projectDir)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, settings.ReviewSnapshotToDTO(
		wire.SettingsScope(string(scope)),
		snapAfter,
	))
}
