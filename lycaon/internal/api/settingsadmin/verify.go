package settingsadmin

import (
	"net/http"
	"time"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settings"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) HandleGetVerify(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	if scope != llm.SettingsScopeProject {
		s.responses.InvalidQuery(w, requestscope.ErrProjectRequired)
		return
	}
	projectDir := ref.Dir
	s.writeVerify(w, r, projectDir)
}

func (s *Handler) writeVerify(w http.ResponseWriter, r *http.Request, projectDir string) {
	cfg, rejected, err := s.Service.Verify.View(llm.SettingsScopeProject, projectDir)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	detect, hasDetect := s.Service.Verify.ProposalFor(projectDir)
	httpio.WriteJSON(w, http.StatusOK, settings.VerifyToDTO(
		wire.SettingsScopeProject, projectDir, cfg, detect, hasDetect, rejected,
	))
}

func (s *Handler) HandleUpdateVerify(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	if scope != llm.SettingsScopeProject {
		s.responses.InvalidQuery(w, requestscope.ErrProjectRequired)
		return
	}
	projectDir := ref.Dir
	var raw map[string]any
	var req wire.UpdateVerifySettingsRequest
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if !s.responses.RequireJSONObjectKeys(w, raw, "test") {
		return
	}
	if err := s.Service.Verify.UpdateProject(projectDir, func(own *settings.VerifyConfig) error {
		own.Test = settings.VerifyFromDTO(req).Test
		return nil
	}); err != nil {
		if !ProjectSettingsWriteError(s.responses, w, err) {
			s.responses.InternalError(w, r, err)
		}
		return
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaVerify, string(scope), projectDir, "updated")
	s.writeVerify(w, r, projectDir)
}

func (s *Handler) HandleDismissVerify(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	if scope != llm.SettingsScopeProject {
		s.responses.InvalidQuery(w, requestscope.ErrProjectRequired)
		return
	}
	projectDir := ref.Dir
	var raw map[string]any
	var req wire.DismissVerifySettingsRequest
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if !s.responses.RequireJSONObjectKeys(w, raw, "dismissed") {
		return
	}
	if req.Dismissed {
		s.Service.Verify.DismissProposal(projectDir, time.Now().UTC().Format(time.RFC3339))
	} else {
		s.Service.Verify.UndismissProposal(projectDir)
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaVerify, string(scope), projectDir, "updated")
	s.writeVerify(w, r, projectDir)
}
