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
	skips, err := s.reviewSkips(r, scope, ref)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, settings.ReviewToDTO(
		wire.SettingsScope(string(scope)),
		s.Service.Review.Layers(scope, ref.Dir),
		s.Service.Review.MergedFrom(scope, ref.Dir),
		s.Service.Review.ProjectRejected(ref.Dir),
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
			ID: skip.ID, Path: projectroot.DisplayPath(roots, "", skip.RootID, skip.Path), EndsAt: skip.EndsAt,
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
	cfg := s.Service.Review.Layers(scope, projectDir).Own
	if _, ok := raw["review_paths"]; ok {
		if raw["review_paths"] == nil {
			cfg.ReviewPaths = nil
		} else {
			cfg = settings.ReviewFromDTO(req)
		}
	}
	switch scope {
	case llm.SettingsScopeProject:
		if err := s.Service.Review.PutProject(projectDir, cfg); err != nil {
			if !ProjectSettingsWriteError(s.responses, w, err) {
				s.responses.InternalError(w, r, err)
			}
			return
		}
	default:
		if err := s.Service.Review.PutGlobal(cfg); err != nil {
			s.responses.InternalError(w, r, err)
			return
		}
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaReview, string(scope), projectDir, "updated")
	s.writeReview(w, r, scope, ref)
}
