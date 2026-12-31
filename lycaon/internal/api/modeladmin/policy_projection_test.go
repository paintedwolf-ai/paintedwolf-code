package modeladmin

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/llm/policytest"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestEffectivePolicyResolvesInheritedLiteWithoutChangingOverlay(t *testing.T) {
	remote := llm.ModelRef{ProviderID: "remote", Model: "chosen"}
	handler := &Handler{service: &llm.Service{Policy: policytest.New(t, llm.ModelPolicy{Coordinator: remote}), Registry: &llm.Registry{}}}
	for _, effective := range []bool{true, false} {
		path := "/v1/settings/model-policy"
		if effective {
			path += "?effective=true"
		}
		response := httptest.NewRecorder()
		handler.GetPolicy(response, httptest.NewRequest("GET", path, nil))
		if response.Code != 200 {
			t.Fatalf("response: %s", response.Body.String())
		}
		var policy wire.ModelPolicy
		testutil.FailErr(t, "decode policy", json.Unmarshal(response.Body.Bytes(), &policy))
		if effective && (policy.Lite == nil || policy.Lite.ProviderID != remote.ProviderID) {
			t.Fatalf("effective lite = %+v", policy.Lite)
		}
		if !effective && policy.Lite != nil {
			t.Fatalf("overlay acquired default: %+v", policy.Lite)
		}
	}
	if handler.Registry() == nil {
		t.Fatal("expected non-nil registry")
	}
	withProvider := func(req *http.Request, id string) *http.Request {
		req.Header.Set("Content-Type", "application/json")
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("provider_id", id)
		return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	}

	rec := httptest.NewRecorder()
	handler.DeleteLocalModel(rec, withProvider(httptest.NewRequest(http.MethodDelete, "/v1/providers/other/local-model", nil), "other"))
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusBadRequest {
		t.Fatalf("DeleteLocalModel(other) status = %d, want 400 or 404: %s", rec.Code, rec.Body.String())
	}
	errRec := httptest.NewRecorder()
	handler.modelOperationResponse(errRec, errors.New("invalid local model"))
	if errRec.Code == http.StatusOK {
		t.Fatalf("expected error status from modelOperationResponse")
	}
	okRec := httptest.NewRecorder()
	handler.modelOperationResponse(okRec, nil)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from modelOperationResponse, got %d", okRec.Code)
	}

	otherSelRec := httptest.NewRecorder()
	handler.SelectLocalModel(otherSelRec, withProvider(httptest.NewRequest(http.MethodPut, "/v1/providers/other/local-model", strings.NewReader(`{"model":"m1"}`)), "other"))
	if otherSelRec.Code != http.StatusNotFound && otherSelRec.Code != http.StatusBadRequest {
		t.Fatalf("SelectLocalModel(other) status = %d, want 400 or 404: %s", otherSelRec.Code, otherSelRec.Body.String())
	}
	localSelRec := httptest.NewRecorder()
	handler.SelectLocalModel(localSelRec, withProvider(httptest.NewRequest(http.MethodPut, "/v1/providers/local/local-model", strings.NewReader(`{"model":"m1"}`)), llm.IncludedProviderID))
	if localSelRec.Code == http.StatusOK {
		t.Fatalf("SelectLocalModel(local without catalog) unexpectedly returned 200: %s", localSelRec.Body.String())
	}
	if err := handler.ImportLocalModel(t.Context(), "m1", "/tmp/bundle"); err == nil {
		t.Fatal("ImportLocalModel without configured local runtime succeeded")
	}
}
