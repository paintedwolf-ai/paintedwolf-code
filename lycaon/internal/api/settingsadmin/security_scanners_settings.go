package settingsadmin

import (
	"net/http"
	"strings"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/settings"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) HandleGetSecurityScannersSettings(w http.ResponseWriter, r *http.Request) {
	cfg := s.Service.SecurityScanners.Effective()
	httpio.WriteJSON(w, http.StatusOK, settings.SecurityScannersToDTO(cfg, s.Service.SecurityScanners.MergedFrom()))
}

func (s *Handler) HandleUpdateSecurityScannersSettings(w http.ResponseWriter, r *http.Request) {
	var raw map[string]any
	var req wire.UpdateSecurityScannersSettingsRequest
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}

	_, enabledSent := raw["enabled"]
	_, scopeSent := raw["landed_change_scope"]
	_, verifySent := raw["source_verify"]
	if raw["landed_change_scope"] != nil {
		if msg := settings.ValidateLandedChangeScope(string(req.LandedChangeScope)); msg != "" {
			s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "landed_change_scope"}, msg)
			return
		}
	}
	if raw["source_verify"] != nil {
		if msg := settings.ValidateSourceVerify(string(req.SourceVerify)); msg != "" {
			s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "source_verify"}, msg)
			return
		}
	}

	if err := s.Service.SecurityScanners.UpdateGlobal(func(overlay *settings.SecurityScannersUserOverlay) {
		if enabledSent {
			overlay.Enabled = nil
			if raw["enabled"] != nil {
				overlay.Enabled = &req.Enabled
			}
		}
		if scopeSent {
			overlay.LandedChangeScope = nil
			if raw["landed_change_scope"] != nil {
				v := strings.TrimSpace(string(req.LandedChangeScope))
				overlay.LandedChangeScope = &v
			}
		}
		if verifySent {
			overlay.SourceVerify = nil
			if raw["source_verify"] != nil {
				v := strings.TrimSpace(string(req.SourceVerify))
				overlay.SourceVerify = &v
			}
		}
	}); err != nil {
		s.responses.SettingsSaveError(w, r, err)
		return
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaSecurityScanners, "global", "", "updated")
	cfg := s.Service.SecurityScanners.Effective()
	httpio.WriteJSON(w, http.StatusOK, settings.SecurityScannersToDTO(cfg, s.Service.SecurityScanners.MergedFrom()))
}
