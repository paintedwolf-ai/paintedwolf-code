package modeladmin

import (
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Handler) TestProvider(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "provider_id")
	entry, exists := s.service.Catalog.Get(id)
	if !exists {
		s.responses.Fail(w, wire.ApiErrorCodeProviderNotFound, "provider not found")
		return
	}

	start := time.Now()
	_, err := s.service.Registry.TestConnectivity(r.Context(), id)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		code, message := classifyProviderProbeError(err, entry.RequiresAPIKey)
		if code != wire.ApiErrorCodeProviderNotConfigured && code != wire.ApiErrorCodeProviderConfigurationChanged {
			s.publishProviderEvent(r.Context(), "test_failed", id)
		}
		s.responses.Logger.InfoContext(r.Context(), "provider test failed", "provider_id", id, "code", code, "err", err)
		httpio.WriteJSON(w, http.StatusOK, wire.ProviderProbeResult{
			OK:        false,
			Code:      code,
			Message:   message,
			LatencyMs: latency,
		})
		return
	}
	s.service.ResetPlanes()
	s.publishProviderEvent(r.Context(), "models_refreshed", id)
	httpio.WriteJSON(w, http.StatusOK, wire.ProviderProbeResult{
		OK:        true,
		LatencyMs: latency,
	})
}

func classifyProviderProbeError(err error, requiresAPIKey bool) (wire.ApiErrorCode, string) {
	if _, ok := failure.AsProviderNotConfigured(err); ok {
		if requiresAPIKey {
			return wire.ApiErrorCodeProviderNotConfigured, "No API key is saved for this provider."
		}
		return wire.ApiErrorCodeProviderNotConfigured, "The provider is not configured."
	}
	if _, ok := failure.AsProviderCredentialRejected(err); ok {
		return wire.ApiErrorCodeProviderCredentialRejected, "The provider rejected the API key."
	}
	if _, ok := failure.AsProviderConfigurationChanged(err); ok {
		return wire.ApiErrorCodeProviderConfigurationChanged, "The provider configuration changed while the test was running. Run the test again."
	}
	if _, ok := failure.AsProviderRateLimited(err); ok {
		return wire.ApiErrorCodeProviderRateLimited, "The provider rate-limited the connection check. Try again shortly."
	}
	if _, ok := failure.AsProviderServer(err); ok {
		return wire.ApiErrorCodeProviderServerError, "The provider returned a server error."
	}
	if refused, ok := httpclient.AsRedirectRefused(err); ok {
		return wire.ApiErrorCodeEndpointRedirected, failure.RedirectedMessage(refused)
	}
	if httpclient.Unreachable(err) {
		return wire.ApiErrorCodeModelCatalogUnreachable, "Could not reach the provider."
	}
	return wire.ApiErrorCodeModelCatalogRefreshFailed, "The provider rejected the request or returned an invalid response."
}

func (s *Handler) RefreshModels(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "provider_id"))
	entry, ok := s.service.Catalog.Get(id)
	if !ok {
		s.responses.Fail(w, wire.ApiErrorCodeProviderNotFound, "provider not found")
		return
	}
	if spec, _ := providerkind.Lookup(entry.Kind); spec.BundledRuntime() {
		s.service.Registry.RefreshDiscovery(id)
		s.publishProviderEvent(r.Context(), "models_refreshed", id)
		httpio.WriteJSON(w, http.StatusOK, s.findProviderMeta(r.Context(), id))
		return
	}
	if err := s.service.Registry.RefreshModels(r.Context(), id); err != nil {
		if _, notConfigured := failure.AsProviderNotConfigured(err); notConfigured {
			s.responses.Fail(w, wire.ApiErrorCodeProviderNotConfigured, "provider is not configured")
			return
		}
		if refused, ok := httpclient.AsRedirectRefused(err); ok {
			details := map[string]any{"provider_id": id}
			if refused.Address != "" {
				details["address"] = refused.Address
			}
			s.responses.FailDetails(w, wire.ApiErrorCodeEndpointRedirected, details, failure.RedirectedMessage(refused))
			return
		}
		if httpclient.Unreachable(err) {
			s.responses.Fail(w, wire.ApiErrorCodeModelCatalogUnreachable, "could not reach the provider to refresh the model list")
			return
		}
		s.responses.Fail(w, wire.ApiErrorCodeModelCatalogRefreshFailed, "provider rejected or returned an invalid model catalog response")
		return
	}
	s.publishProviderEvent(r.Context(), "models_refreshed", id)
	httpio.WriteJSON(w, http.StatusOK, s.findProviderMeta(r.Context(), id))
}
