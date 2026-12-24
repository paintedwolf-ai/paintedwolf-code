package settingsadmin

import (
	"net/http"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) HandleGetFileSummariesSettings(w http.ResponseWriter, r *http.Request) {
	s.writeFileSummaries(w, r)
}

func (s *Handler) writeFileSummaries(w http.ResponseWriter, r *http.Request) {
	enabled, err := s.Service.FileSummaries.Enabled()
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, wire.FileSummariesSettingsResponse{Enabled: enabled})
}

func (s *Handler) HandleUpdateFileSummariesSettings(w http.ResponseWriter, r *http.Request) {
	var raw map[string]any
	var req wire.UpdateFileSummariesSettingsRequest
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	if _, ok := raw["enabled"]; ok {
		enabled := raw["enabled"] == nil || req.Enabled
		if err := s.Sources.Briefings.FileBriefings.SetEnabled(r.Context(), enabled); err != nil {
			s.responses.InternalError(w, r, err)
			return
		}
		if host := s.Sources.Briefings.Engine.Host(); !enabled && host != nil {
			if err := host.Purge(r.Context(), s.Events); err != nil {
				s.responses.InternalError(w, r, err)
				return
			}
		}
		projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaFileSummaries, "global", "", "updated")
	}
	s.writeFileSummaries(w, r)
}
