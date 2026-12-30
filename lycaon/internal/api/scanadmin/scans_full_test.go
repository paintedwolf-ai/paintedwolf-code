package scanadmin

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestWriteFullScanErrorReportsUnreadSelection(t *testing.T) {
	h := Handler{responses: &httpio.Responder{}}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/scans/full", nil)
	h.writeFullScanError(w, r, &scancatalog.UnreadSelectionError{Cause: errors.New("broken scanners.yaml")})
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d (body=%s)", w.Code, http.StatusConflict, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), string(wire.ApiErrorCodeNoScannerAvailable)) || !strings.Contains(w.Body.String(), "broken scanners.yaml") {
		t.Fatalf("body = %s, want code %s and cause", w.Body.String(), wire.ApiErrorCodeNoScannerAvailable)
	}
}

func TestApplyScannerSelectionLogsApplyError(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	db := testdbfixture.Open(t, "scanadmin.db")
	store := scan.NewSQLStore(db)
	coord := scan.NewCoordinator(store, nil, nil)
	reg := &scantest.MockRegistry{Scanner: &scantest.MockScanner{IDVal: "mock"}}
	cad := scancadence.New(store, coord, reg, nil, scancfg.DefaultGatesConfig(), nil)
	called := 0
	cad.AttachedRoots = func(context.Context) ([]string, error) {
		called++
		return nil, errors.New("roots unavailable")
	}
	h := Handler{Deps: Deps{Cadence: cad}}
	h.applyScannerSelection(t.Context())
	if called != 1 {
		t.Fatalf("AttachedRoots calls = %d, want 1", called)
	}
	if out := logs.String(); !strings.Contains(out, "apply scanner selection") || !strings.Contains(out, "roots unavailable") {
		t.Fatalf("warning log = %q, want apply scanner selection error", out)
	}
}

func TestUpdateAndDeleteScannerApplySelection(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	db := testdbfixture.Open(t, "scanadmin-update.db")
	store := scan.NewSQLStore(db)
	coord := scan.NewCoordinator(store, nil, nil)
	reg := &scantest.MockRegistry{Scanner: &scantest.MockScanner{IDVal: "lycaon-sca"}}
	cad := scancadence.New(store, coord, reg, nil, scancfg.DefaultGatesConfig(), nil)
	applied := 0
	cad.AttachedRoots = func(context.Context) ([]string, error) {
		applied++
		return nil, nil
	}
	h := Handler{
		responses: &httpio.Responder{Logger: slog.Default()},
		Deps: Deps{
			ModuleRoot: filepath.Join(testutil.CheckoutRoot(t), "lycaon"),
			Registry:   reg,
			Cadence:    cad,
		},
	}

	withScannerID := func(r *http.Request, id string) *http.Request {
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("scanner_id", id)
		return r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rctx))
	}

	patchW := httptest.NewRecorder()
	patchBody := `{"engine":"custom-sca","scope_kind":"dependencies","command":["true","{{scan_target}}"],"output_parser":"sarif","categories":["sca"],"runtime":{"soft_limit_ms":60000,"hard_limit_ms":120000,"cpu_units":1,"parallelism":1}}`
	patchR := withScannerID(httptest.NewRequest(http.MethodPatch, "/v1/scanners/lycaon-sca", strings.NewReader(patchBody)), "lycaon-sca")
	patchR.Header.Set("Content-Type", "application/json")
	h.HandleUpdateScanner(patchW, patchR)
	if patchW.Code != http.StatusOK {
		t.Fatalf("PATCH status = %d, want 200 (body=%s)", patchW.Code, patchW.Body.String())
	}

	delW := httptest.NewRecorder()
	delR := withScannerID(httptest.NewRequest(http.MethodDelete, "/v1/scanners/lycaon-sca", nil), "lycaon-sca")
	h.HandleDeleteScanner(delW, delR)
	if delW.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204 (body=%s)", delW.Code, delW.Body.String())
	}
	if applied != 2 {
		t.Fatalf("ApplySelection calls = %d, want 2", applied)
	}
}
