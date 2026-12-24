package settingsadmin

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsfile"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) HandleGetReview(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	s.writeReview(w, r, scope, ref)
}

func (s *Handler) writeReview(w http.ResponseWriter, r *http.Request, scope llm.SettingsScope, ref settings.ProjectRef) {
	layers := s.Service.Review.Layers(scope, ref.Dir)
	if layers.Unread != nil {
		s.responses.InternalError(w, r, layers.Unread)
		return
	}
	version, err := layers.Own.PathsVersion()
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	skips, err := s.reviewSkips(r, scope, ref)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, settings.ReviewToDTO(
		wire.SettingsScope(string(scope)),
		layers,
		version,
		skips,
	))
}

func (s *Handler) reviewSkips(r *http.Request, scope llm.SettingsScope, ref settings.ProjectRef) ([]wire.ContentReviewSkip, error) {
	if scope != llm.SettingsScopeProject {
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
	s.writeReview(w, r, scope, ref)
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
	change := func(own *settings.ReviewConfig) error {
		if _, set := raw["review_paths"]; !set {
			return nil
		}
		version, err := own.PathsVersion()
		if err == nil && string(version) != req.ReviewPathsVersion {
			err = settingsfile.ErrChanged
		}
		own.ReviewPaths = settings.ReviewFromDTO(req).ReviewPaths
		return err
	}
	if scope == llm.SettingsScopeProject {
		err = s.Service.Review.UpdateProject(projectDir, change)
	} else {
		err = s.Service.Review.UpdateGlobal(change)
	}
	if err != nil {
		if !ProjectSettingsWriteError(s.responses, w, err) {
			s.responses.InternalError(w, r, err)
		}
		return
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaReview, string(scope), projectDir, "updated")
	s.writeReview(w, r, scope, ref)
}
