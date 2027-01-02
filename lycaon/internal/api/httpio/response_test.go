package httpio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func decodeErrorBody(t *testing.T, w *httptest.ResponseRecorder) wire.ErrorResponse {
	t.Helper()
	var body wire.ErrorResponse
	testutil.FailErr(t, "decode error envelope", json.Unmarshal(w.Body.Bytes(), &body))
	return body
}

func TestFailDerivesStatusFromCode(t *testing.T) {
	responder := &Responder{}
	for _, code := range []wire.ApiErrorCode{
		wire.ApiErrorCodeSessionNotFound,
		wire.ApiErrorCodeInvalidRequest,
		wire.ApiErrorCodeProjectMutationInProgress,
		wire.ApiErrorCodeBodyTooLarge,
	} {
		w := httptest.NewRecorder()
		responder.Fail(w, code, "diagnostic")
		if w.Code != code.HTTPStatus() {
			t.Fatalf("%s answered %d, want %d", code, w.Code, code.HTTPStatus())
		}
		body := decodeErrorBody(t, w)
		if body.Code != code || body.Message != "diagnostic" {
			t.Fatalf("%s envelope = %+v", code, body)
		}
	}
}

func TestFailReasonCarriesReasonInDetails(t *testing.T) {
	w := httptest.NewRecorder()
	(&Responder{}).FailReason(w, wire.ApiErrorCodeInvalidRequest, "name is required")
	body := decodeErrorBody(t, w)
	if w.Code != http.StatusBadRequest || body.Details["reason"] != "name is required" {
		t.Fatalf("status %d envelope %+v", w.Code, body)
	}
}

func TestInvalidQueryNamesParam(t *testing.T) {
	w := httptest.NewRecorder()
	(&Responder{}).InvalidQuery(w, &QueryParameterError{Parameter: "limit", Reason: "must be an integer"})
	body := decodeErrorBody(t, w)
	if w.Code != http.StatusBadRequest || body.Code != wire.ApiErrorCodeInvalidQuery || body.Details["param"] != "limit" {
		t.Fatalf("status %d envelope %+v", w.Code, body)
	}
}

func TestDecodeErrorSeparatesTypeErrorsFromMalformedJSON(t *testing.T) {
	responder := &Responder{Logger: slog.New(slog.DiscardHandler)}
	var dst struct {
		Limit int `json:"limit"`
	}
	typeErr := DecodeStrictJSON(strings.NewReader(`{"limit":"ten"}`), &dst)
	w := httptest.NewRecorder()
	responder.DecodeError(w, httptest.NewRequest(http.MethodPost, "/v1/x", nil), typeErr)
	body := decodeErrorBody(t, w)
	if body.Code != wire.ApiErrorCodeInvalidRequest || body.Details["field"] != "limit" {
		t.Fatalf("type error envelope = %+v", body)
	}

	malformed := DecodeStrictJSON(strings.NewReader(`{"limit":`), &dst)
	w = httptest.NewRecorder()
	responder.DecodeError(w, httptest.NewRequest(http.MethodPost, "/v1/x", nil), malformed)
	if body := decodeErrorBody(t, w); body.Code != wire.ApiErrorCodeInvalidJson {
		t.Fatalf("malformed envelope = %+v", body)
	}
}

func TestAssignmentDiagnosticsKeepPrivateInputOutOfLogs(t *testing.T) {
	var log strings.Builder
	responder := &Responder{Logger: slog.New(slog.NewJSONHandler(&log, nil))}
	req := httptest.NewRequest(http.MethodPatch, "/v1/settings/model-policy", nil)
	w := httptest.NewRecorder()
	responder.ModelAssignmentError(w, req, &llm.ModelCatalogUnavailableError{
		Role: llm.PolicySlotLite, ProviderID: "private-provider", Model: "private-model", Cause: errors.New("private-upstream"),
	})
	var record map[string]any
	testutil.FailErr(t, "decode assignment log", json.Unmarshal([]byte(log.String()), &record))
	if record["role"] != llm.PolicySlotLite || record["reject_code"] != string(wire.ApiErrorCodeProviderCatalogUnavailable) ||
		strings.Contains(log.String(), "private") || strings.Contains(w.Body.String(), "private-upstream") {
		t.Fatalf("unsafe or incomplete assignment diagnostics: %s %s", log.String(), w.Body.String())
	}
	w = httptest.NewRecorder()
	responder.ModelAssignmentError(w, req, errors.New("private-validation"))
	if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("untyped validation failure leaked details: %s", w.Body.String())
	}
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	w = httptest.NewRecorder()
	responder.ModelAssignmentError(w, req.WithContext(ctx), context.Canceled)
	if w.Code != StatusClientClosedRequest {
		t.Fatalf("canceled assignment = %d", w.Code)
	}
}

func TestABrokenSettingsFileIsNamedToThePerson(t *testing.T) {
	responder := &Responder{Logger: slog.New(slog.DiscardHandler), Notices: loadTestNotices(t)}
	for name, tc := range map[string]struct {
		err  error
		code wire.ApiErrorCode
		told []string
	}{
		"broken file": {
			err:  fmt.Errorf("save: %w", &settingsoverlay.DeviceFileRepairError{Path: "/home/me/limits.yaml", Err: errors.New("line 3 is no setting")}),
			code: wire.ApiErrorCodeDeviceSettingsNeedRepair, told: []string{"limits.yaml", "line 3 is no setting"},
		},
		"other fault": {err: errors.New("disk offline"), code: wire.ApiErrorCodeInternalError},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			responder.SettingsSaveError(rec, httptest.NewRequest(http.MethodPatch, "/v1/settings/limits", nil), tc.err)
			body := decodeErrorBody(t, rec)
			if rec.Code != tc.code.HTTPStatus() || body.Code != tc.code {
				t.Fatalf("answered %d %s, want %s", rec.Code, body.Code, tc.code)
			}
			for _, want := range tc.told {
				if !strings.Contains(body.Message, want) {
					t.Errorf("message %q leaves out %q", body.Message, want)
				}
			}
		})
	}
}
