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
	s.writeSecurityScanners(w, r)
}

func (s *Handler) writeSecurityScanners(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.Service.SecurityScanners.Read()
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, settings.SecurityScannersToDTO(cfg, s.Service.SecurityScanners.MergedFrom()))
}

func (s *Handler) HandleUpdateSecurityScannersSettings(w http.ResponseWriter, r *http.Request) {
	var raw map[string]any
	var req wire.UpdateSecurityScannersSettingsRequest
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}

	_, setEnabled := raw["enabled"]
	_, setScope := raw["landed_change_scope"]
	_, setVerify := raw["source_verify"]
	// Null clears a field, so the bundled default applies.
	var next settings.SecurityScannersUserOverlay
	if raw["enabled"] != nil {
		next.Enabled = &req.Enabled
	}
	if raw["landed_change_scope"] != nil {
		if msg := settings.ValidateLandedChangeScope(string(req.LandedChangeScope)); msg != "" {
			s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "landed_change_scope"}, msg)
			return
		}
		v := strings.TrimSpace(string(req.LandedChangeScope))
		next.LandedChangeScope = &v
	}
	if raw["source_verify"] != nil {
		if msg := settings.ValidateSourceVerify(string(req.SourceVerify)); msg != "" {
			s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "source_verify"}, msg)
			return
		}
		v := strings.TrimSpace(string(req.SourceVerify))
		next.SourceVerify = &v
	}
	if err := s.Service.SecurityScanners.UpdateGlobal(func(own *settings.SecurityScannersUserOverlay) error {
		if setEnabled {
			own.Enabled = next.Enabled
		}
		if setScope {
			own.LandedChangeScope = next.LandedChangeScope
		}
		if setVerify {
			own.SourceVerify = next.SourceVerify
		}
		return nil
	}); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaSecurityScanners, "global", "", "updated")
	s.writeSecurityScanners(w, r)
}
