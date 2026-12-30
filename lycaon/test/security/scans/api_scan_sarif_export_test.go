package scans

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scannerfixture "github.com/lycaon/lycaon/internal/scan/scantest"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/security"
	"github.com/lycaon/lycaon/test/wiring"
)

type blockingSecretScanner struct {
	*scannerfixture.MockScanner
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
}

func (b *blockingSecretScanner) Run(ctx context.Context, _ scan.ScanRequest) (*scanoutput.Result, error) {
	b.startedOnce.Do(func() { close(b.started) })
	select {
	case <-b.release:
		return &scanoutput.Result{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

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
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	reg := &scannerfixture.MockRegistry{Scanner: &blockingSecretScanner{
		MockScanner: &scannerfixture.MockScanner{
			CategoryList: []wire.ScanCategory{wire.ScanCategorySecret},
		},
		started: started,
		release: release,
	}}
	h := wiring.BuildForTest(t, wiring.WithScanRegistry(reg))
	h.Start(t)
	projectDir := t.TempDir()
	created := security.EnqueueCodeScan(t, h.Server, projectDir, []wire.ScanCategory{wire.ScanCategorySecret})
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("held scan never started before test context ended")
	}

	req := security.AuthedRequest(t, http.MethodGet, security.ScanURL(created.ProjectID, created.ID)+"/sarif", nil)
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("inflight export status = %d body=%s", w.Code, w.Body.String())
	}
	security.AssertResponseMatchesOpenAPI(t, w, http.MethodGet, "/v1/projects/{id}/scans/{scan_id}/sarif", map[string]string{"id": created.ProjectID, "scan_id": created.ID})
}
