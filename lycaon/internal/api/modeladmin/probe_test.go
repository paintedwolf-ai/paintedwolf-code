package modeladmin

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/httpclient"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestRefreshIncludedModelReportsLocalRuntimeState(t *testing.T) {
	dir := t.TempDir()
	catalog, err := llm.NewProviderCatalogAt(filepath.Join(dir, "providers.local.yaml"))
	testutil.FailErr(t, "load provider catalog", err)
	initial := nativegen.Readiness{State: "unavailable", Action: "none", Detail: "Fixture runtime is unavailable."}
	registry, err := llm.NewRegistry(t.Context(), catalog, credentialstest.Open(t, filepath.Join(dir, "vault.age")),
		&nativegen.Availability{Initial: initial})
	testutil.FailErr(t, "create provider registry", err)
	service := &llm.Service{Catalog: catalog, Registry: registry}
	t.Cleanup(func() {
		testutil.FailErr(t, "close provider registry", service.Close(context.WithoutCancel(t.Context())))
	})
	handler := New(service, projecttest.NewRegistry(t), events.NewMemoryHub(), &httpio.Responder{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	router := chi.NewRouter()
	router.Post("/v1/providers/{provider_id}/refresh-models", handler.RefreshModels)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/providers/"+llm.IncludedProviderID+"/refresh-models", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)

	var meta wire.ProviderMeta
	testutil.FailErr(t, "decode included provider state", json.Unmarshal(response.Body.Bytes(), &meta))
	if response.Code != http.StatusOK || meta.ID != llm.IncludedProviderID || meta.Kind != "nativegen" {
		t.Fatalf("refresh returned %d for provider %q of kind %q", response.Code, meta.ID, meta.Kind)
	}
	if meta.Configured || meta.ReadyToAssign || meta.LocalRuntime == nil || meta.LocalRuntime.State != wire.LocalRuntimeState(initial.State) || meta.LocalRuntime.Detail != initial.Detail {
		t.Fatalf("refresh provider state = %+v, want unavailable local runtime", meta)
	}
}

func TestProviderTestNamesWhereAnAddressRedirects(t *testing.T) {
	const moved = "https://models.example"
	refused := &url.Error{Op: "Get", URL: "http://models.example", Err: &httpclient.RedirectRefusedError{Status: http.StatusFound, Address: moved}}
	code, message := classifyProviderProbeError(refused, true)
	if code != wire.ApiErrorCodeEndpointRedirected || !strings.Contains(message, moved) {
		t.Fatalf("classified as %s: %s", code, message)
	}
}
