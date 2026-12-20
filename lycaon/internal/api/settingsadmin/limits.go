package settingsadmin

import (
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
func (s *Handler) writeEffectiveLimits(w http.ResponseWriter, scope llm.SettingsScope, projectDir string) {
	var roots []string
	if scope == llm.SettingsScopeProject {
		roots = []string{projectDir}
	}
	_, derived := s.Sessions.Limits.ResolveRoots(roots)
	httpio.WriteJSON(w, http.StatusOK, settings.LimitsToDTO(
		wire.SettingsScope(string(scope)),
		settings.ApplyDerivedSessionLimits(s.Service.Limits.Get(scope, projectDir), derived),
		s.Service.Limits.MergedFrom(scope, projectDir),
		s.Service.Limits.ProjectRejected(projectDir),
	))
}

var projectSpendRefusalMessage = map[wire.ApiErrorCode]string{
	wire.ApiErrorCodeProjectSpendLooser:          "a project can only tighten the device's spend guardrail",
	wire.ApiErrorCodeProjectSpendCeilingRequired: "a project's spend settings apply only with a spend ceiling turned on for it",
}

func (s *Handler) HandleGetLimits(w http.ResponseWriter, r *http.Request) {
	scope, ref, err := requestscope.Settings(r, s.Projects)
	projectDir := ref.Dir
	if err != nil {
		requestscope.ScopeError(s.responses, w, r, err)
		return
	}
	s.writeEffectiveLimits(w, scope, projectDir)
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

	current := s.Service.Limits.Get(scope, projectDir)
	var base settings.SessionLimits
	if scope == llm.SettingsScopeProject {
		base = s.Service.Limits.Get(llm.SettingsScopeGlobal, "")
	} else {
		base = settings.DefaultSessionLimits()
	}
	lim := applyLimitsPatch(current, base, raw, req)

	switch scope {
	case llm.SettingsScopeProject:
		overlay, refusal := settings.ProjectSpendOverlay(lim, base, slices.Collect(maps.Keys(raw)))
		if refusal != nil {
			code := refusal.Code()
			s.responses.FailDetails(w, code, map[string]any{"field": refusal.Field}, projectSpendRefusalMessage[code])
			return
		}
		lim = overlay
		if err := s.Service.Limits.PutProject(projectDir, lim); err != nil {
			if !ProjectSettingsWriteError(s.responses, w, err) {
				s.responses.InternalError(w, r, err)
			}
			return
		}
	default:
		if err := s.Service.Limits.PutGlobal(lim); err != nil {
			s.responses.InternalError(w, r, err)
			return
		}
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaLimits, string(scope), projectDir, "updated")
	s.writeEffectiveLimits(w, scope, projectDir)
}
