package scans

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/security"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestAPIScanSARIFExportHappyPath(t *testing.T) {
	projectDir := security.ScanFixtureDir(t)
	h := wiring.BuildForTest(t, wiring.WithBundledScanners())
	h.Start(t)
	created := security.EnqueueCodeScan(t, h.Server, projectDir, []wire.ScanCategory{wire.ScanCategorySecret})
	got := security.WaitScanComplete(t, h.Server, created.ProjectID, created.ID)
	if got.Status != wire.CodeScanStatusComplete {
		t.Fatalf("scan status = %q", got.Status)
	}

	req := security.AuthedRequest(t, http.MethodGet, security.ScanURL(created.ProjectID, created.ID)+"/sarif", nil)
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /v1/projects/{id}/scans/{scan_id}/sarif status = %d body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/sarif+json" {
		t.Fatalf("content-type = %q", ct)
	}
	var sarif struct {
		Version string `json:"version"`
		Runs    []struct {
			Results []json.RawMessage `json:"results"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &sarif); err != nil {
		t.Fatalf("decode SARIF: %v body=%s", err, w.Body.String())
	}
	if got.FindingsCount == 0 {
		t.Fatal("the secret fixture scan reported no findings")
	}
	if sarif.Version != "2.1.0" || len(sarif.Runs) != 1 || len(sarif.Runs[0].Results) != got.FindingsCount {
		t.Fatalf("SARIF version %q with %d runs, want 2.1.0 with one run of %d results", sarif.Version, len(sarif.Runs), got.FindingsCount)
	}
	security.AssertResponseMatchesOpenAPI(t, w, http.MethodGet, "/v1/projects/{id}/scans/{scan_id}/sarif", map[string]string{"id": created.ProjectID, "scan_id": created.ID})
}

func TestAPIScanSARIFExportRejectsIncomplete(t *testing.T) {
	for _, terminal := range []wire.CodeScanStatus{wire.CodeScanStatusComplete, wire.CodeScanStatusFailed} {
		t.Run(string(terminal), func(t *testing.T) {
			reg := &scannerfixture.MockRegistry{Scanner: &scannerfixture.MockScanner{CategoryList: []wire.ScanCategory{wire.ScanCategorySecret}}}
			h := wiring.BuildForTest(t, wiring.WithScanRegistry(reg))
			created := security.EnqueueCodeScan(t, h.Server, security.ScanFixtureDir(t), []wire.ScanCategory{wire.ScanCategorySecret})
			store := scan.NewSQLStore(h.DB)
			check := func(status wire.CodeScanStatus) {
				t.Helper()
				got, err := store.Reads.Get(t.Context(), created.ID)
				testutil.FailErr(t, "read scan state", err)
				if got == nil || got.Status != status {
					t.Fatalf("scan = %+v, want %s", got, status)
				}
				req := security.AuthedRequest(t, http.MethodGet, security.ScanURL(created.ProjectID, created.ID)+"/sarif", nil)
				w := httptest.NewRecorder()
				h.Server.ServeHTTP(w, req)
				if status == wire.CodeScanStatusComplete {
					if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/sarif+json" {
						t.Fatalf("completed export = %d %s", w.Code, w.Body.String())
					}
					return
				}
				if w.Code != http.StatusConflict {
					t.Fatalf("%s export = %d %s", status, w.Code, w.Body.String())
				}
				security.AssertResponseMatchesOpenAPI(t, w, http.MethodGet, "/v1/projects/{id}/scans/{scan_id}/sarif", map[string]string{"id": created.ProjectID, "scan_id": created.ID})
			}
			check(wire.CodeScanStatusPending)
			claimed, err := store.Runs.ClaimNext(t.Context())
			testutil.FailErr(t, "claim scan", err)
			check(wire.CodeScanStatusRunning)
			var won bool
			if terminal == wire.CodeScanStatusComplete {
				won, err = store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{})
			} else {
				won, err = store.Runs.FinalizeFailure(t.Context(), claimed, terminal, "SCAN_FAILED", "scanner stopped")
			}
			testutil.FailErr(t, "finish scan", err)
			if !won {
				t.Fatal("lost scan claim")
			}
			check(terminal)
		})
	}
}
