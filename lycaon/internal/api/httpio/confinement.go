package httpio

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// ConfinementError maps a required-confinement refusal to its typed 503
// response. Reports whether it handled err.
func (s *Responder) ConfinementError(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, confine.ErrNotConfined) {
		return false
	}
	var details map[string]any
	var unavailable *linuxsandbox.Unavailability
	if errors.As(err, &unavailable) && unavailable != nil {
		details = map[string]any{}
		if unavailable.Code != "" {
			details["reason"] = unavailable.Code
		}
		if unavailable.Remedy != "" {
			details["remedy"] = string(unavailable.Remedy)
		}
		if unavailable.Profile != "" {
			details["profile"] = unavailable.Profile
		}
		if len(details) == 0 {
			details = nil
		}
	}
	if s.Logger != nil {
		attrs := []any{"error", err}
		if unavailable != nil && unavailable.Code != "" {
			attrs = append(attrs, "reason", unavailable.Code)
		}
		if r != nil {
			ctx := r.Context()
			attrs = append(attrs, "path", r.URL.Path, "method", r.Method)
			if reqID := middleware.GetReqID(ctx); reqID != "" {
				attrs = append(attrs, "request_id", reqID)
			}
			s.Logger.WarnContext(ctx, "confinement unavailable", attrs...)
		} else {
			s.Logger.Warn("confinement unavailable", attrs...)
		}
	}
	s.FailDetails(w, wire.ApiErrorCodeConfinementUnavailable, details, "process confinement is unavailable on this host")
	return true
}
