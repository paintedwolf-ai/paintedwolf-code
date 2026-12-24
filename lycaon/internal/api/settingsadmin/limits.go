package settingsadmin

import (
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settings"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// writeEffectiveLimits answers with stored preferences under the scope's derived
// ceilings. projectDir is the primary overlay root, the settings roots a session
// on that root resolves; global scope has none.
func (s *Handler) writeEffectiveLimits(w http.ResponseWriter, r *http.Request, scope llm.SettingsScope, projectDir string) {
	view, err := s.Service.Limits.View(scope, projectDir)
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	var roots []string
	if scope == llm.SettingsScopeProject {
		roots = []string{projectDir}
	}
	_, derived := s.Sessions.Limits.ResolveRoots(roots)
	httpio.WriteJSON(w, http.StatusOK, settings.LimitsToDTO(
		wire.SettingsScope(string(scope)),
		settings.ApplyDerivedSessionLimits(view.Limits, derived),
		view.MergedFrom,
		view.Rejected,
	))
}

func (s *Handler) HandleGetLimits(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	projectDir := ref.Dir
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	s.writeEffectiveLimits(w, r, scope, projectDir)
}

func (s *Handler) HandleUpdateLimits(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	projectDir := ref.Dir
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	var raw map[string]any
	var req wire.SettingsLimitsPatch
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if scope == llm.SettingsScopeProject {
		if fields := settings.DeviceOnlyLimitFields(slices.Collect(maps.Keys(raw))); len(fields) > 0 {
			s.responses.FailDetails(w, wire.ApiErrorCodeProjectLimitsDeviceOnly, map[string]any{"fields": fields},
				"these limits are device settings and cannot be set for a project")
			return
		}
	}
	if field, msg := validateLimitsPatch(raw, req); msg != "" {
		s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": field}, msg)
		return
	}

	if scope == llm.SettingsScopeProject {
		err = s.updateProjectLimits(projectDir, raw, req)
	} else {
		// A limit set to null follows the bundled default again.
		err = s.Service.Limits.UpdateGlobal(func(own *settings.SessionLimits) error {
			*own = applyLimitsPatch(*own, settings.SessionLimits{}, raw, req)
			return nil
		})
	}
	var refusal *settings.ProjectSpendRefusal
	switch {
	case err == nil:
	case errors.As(err, &refusal):
		s.responses.FailDetails(w, refusal.Code(), map[string]any{"field": refusal.Field}, refusal.Error())
		return
	case ProjectSettingsWriteError(s.responses, w, err):
		return
	default:
		s.responses.InternalError(w, r, err)
		return
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaLimits, string(scope), projectDir, "updated")
	s.writeEffectiveLimits(w, r, scope, projectDir)
}

func (s *Handler) updateProjectLimits(projectDir string, raw map[string]any, req wire.SettingsLimitsPatch) error {
	device, err := s.Service.Limits.Get(llm.SettingsScopeGlobal, "")
	if err != nil {
		return err
	}
	return s.Service.Limits.UpdateProject(projectDir, func(own *settings.SessionLimits) error {
		requested := applyLimitsPatch(settings.MergeSessionLimits(device, *own), device, raw, req)
		overlay, refusal := settings.ProjectSpendOverlay(requested, device, slices.Collect(maps.Keys(raw)))
		if refusal != nil {
			return refusal
		}
		*own = overlay
		return nil
	})
}
