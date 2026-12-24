package settingsadmin

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/projectview"
	"github.com/lycaon/lycaon/internal/settings"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) HandleGetPricingSettings(w http.ResponseWriter, r *http.Request) {
	if err := s.Pricing.SyncFromStore(r.Context()); err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	s.writePricing(w, r)
}

func (s *Handler) writePricing(w http.ResponseWriter, r *http.Request) {
	response, err := s.Pricing.Response()
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	httpio.WriteJSON(w, http.StatusOK, response)
}

func (s *Handler) HandleUpdatePricingSettings(w http.ResponseWriter, r *http.Request) {
	var raw map[string]any
	var req wire.SettingsPricing
	if err := httpio.DecodeJSONWithRaw(w, r, &req, &raw); err != nil {
		s.responses.DecodeError(w, r, err)
		return
	}
	_, setTracking := raw["cost_tracking_enabled"]
	_, setSources := raw["sources"]
	change := func(own *settings.PricingUserOverlay) error {
		if setTracking {
			own.CostTrackingEnabled = nil
			if raw["cost_tracking_enabled"] != nil {
				own.CostTrackingEnabled = &req.CostTrackingEnabled
			}
		}
		if setSources {
			own.Sources = nil
			for _, source := range req.Sources {
				own.Sources = append(own.Sources, settings.PricingSourcePref{ID: source.ID, Enabled: source.Enabled})
			}
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.Pricing.ApplySettings(ctx, change); err != nil {
		if errors.Is(err, settings.ErrPricingNoSource) {
			s.responses.Fail(w, wire.ApiErrorCodePricingNoSource, "enable at least one pricing source before turning cost tracking on")
			return
		}
		if errors.Is(err, settings.ErrPricingMultipleSources) {
			s.responses.FailDetails(w, wire.ApiErrorCodeInvalidRequest, map[string]any{"field": "sources", "reason": "name one pricing source"}, "name one pricing source")
			return
		}
		if errors.Is(err, settings.ErrPricingUnknownSource) {
			s.responses.Fail(w, wire.ApiErrorCodePricingSourceNotFound, "the pricing source is not configured")
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	projectview.PublishSettings(s.Events, s.Projects, r.Context(), wire.SettingsAreaPricing, "global", "", "updated")
	s.writePricing(w, r)
}

func (s *Handler) HandleRefreshPricingSource(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "source_id")
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	meta, err := s.Pricing.RefreshSource(ctx, id)
	if err != nil {
		code := settings.RefreshErrorCode(err)
		if code == wire.ApiErrorCodeInternalError {
			s.responses.InternalError(w, r, err)
			return
		}
		s.responses.Fail(w, code, "pricing source refresh failed")
		return
	}
	httpio.WriteJSON(w, http.StatusOK, meta)
}
