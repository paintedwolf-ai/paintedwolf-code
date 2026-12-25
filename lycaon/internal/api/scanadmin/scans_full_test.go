package scanadmin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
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
	db := testdbfixture.Open(t, "scanadmin.db")
	store := scan.NewSQLStore(db)
	coord := scan.NewCoordinator(store, nil, nil)
	reg := &scantest.MockRegistry{Scanner: &scantest.MockScanner{IDVal: "mock"}}
	cad := scancadence.New(store, coord, reg, nil, scancfg.DefaultGatesConfig(), nil)
	cad.AttachedRoots = func(context.Context) ([]string, error) {
		return nil, errors.New("roots unavailable")
	}
	h := Handler{Deps: Deps{Cadence: cad}}
	h.applyScannerSelection(t.Context())
}
