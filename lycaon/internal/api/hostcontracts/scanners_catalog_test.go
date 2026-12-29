package hostcontracts

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/configdir"

	"github.com/lycaon/lycaon/internal/project/projecttest"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestScannersCRUDCreateUserExternal(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")
	home := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, home)
	srv := contractfixture.NewTestServer(t, contractfixture.WithScannerCatalog)

	runtimePolicy := wire.ScanRuntimePolicy{SoftLimitMs: 900000, HardLimitMs: 0, CPUUnits: 1, Parallelism: 1}
	body, err := json.Marshal(wire.CreateCustomScannerRequest{
		Source:       "custom",
		ID:           "fake-ext",
		Engine:       "fake-ext",
		ScopeKind:    string(scancatalog.ScopeSourceDriver),
		Command:      []string{"true", scancatalog.ArgTokenScanTarget},
		OutputParser: "sarif",
		Categories:   []string{"sast"},
		Runtime:      &runtimePolicy,
	})
	testutil.FailErr(t, "marshal create", err)

	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/scanners", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", rec.Code, rec.Body.String())
	}
	var created wire.ScannerSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		testutil.FailErr(t, "decode create", err)
	}
	if created.ID != "fake-ext" || created.Driver != "external" || created.Enabled {
		t.Fatalf("created = %+v", created)
	}
	if created.CatalogSource != "user" {
		t.Fatalf("catalog_source = %q", created.CatalogSource)
	}

	listReq := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/scanners", nil)
	listRec := httptest.NewRecorder()
	srv.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status = %d body=%s", listRec.Code, listRec.Body.String())
	}
	var list wire.ScannerListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &list); err != nil {
		testutil.FailErr(t, "decode list", err)
	}
	found := false
	for _, s := range list.Scanners {
		if s.ID == "fake-ext" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("list missing fake-ext: %+v", list.Scanners)
	}
	data, err := os.ReadFile(filepath.Join(home, "scanners.yaml"))
	testutil.FailErr(t, "read user scanners.yaml", err)
	if !bytes.Contains(data, []byte("fake-ext")) {
		t.Fatalf("user yaml missing id: %s", data)
	}
}

func TestScannersCreateRejectsInvalidRuntime(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	srv := contractfixture.NewTestServer(t, contractfixture.WithScannerCatalog)

	runtimePolicy := wire.ScanRuntimePolicy{SoftLimitMs: 900000, HardLimitMs: 60000, CPUUnits: 1, Parallelism: 1}
	body, err := json.Marshal(wire.CreateCustomScannerRequest{
		Source: "custom",
		ID:     "invalid-runtime", Engine: "invalid-runtime", ScopeKind: string(scancatalog.ScopeSourceDriver),
		Command: []string{"true", scancatalog.ArgTokenScanTarget}, OutputParser: "sarif",
		Categories: []string{"sast"}, Runtime: &runtimePolicy,
	})
	testutil.FailErr(t, "marshal create", err)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/scanners", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("create status = %d want 400 body=%s", rec.Code, rec.Body.String())
	}
}

func TestScannersProjectEnableOnly(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	srv := contractfixture.NewTestServer(t, contractfixture.WithScannerCatalog, contractfixture.WithTrustSurfaces(t))

	projectDir := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, projectDir)
	testutil.FailErr(t, "CreateWithRoot", err)

	listReq := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/scanners", nil)
	listRec := httptest.NewRecorder()
	srv.ServeHTTP(listRec, listReq)
	var list wire.ScannerListResponse
	testutil.FailErr(t, "decode list", json.Unmarshal(listRec.Body.Bytes(), &list))
	if len(list.Scanners) == 0 {
		t.Fatal("expected host scanners")
	}
	hostID := list.Scanners[0].ID

	body, err := json.Marshal(wire.UpdateProjectScannerRequest{Enabled: new(false)})
	testutil.FailErr(t, "marshal patch", err)
	putReq := contractfixture.NewAuthedRequest(http.MethodPatch, "/v1/projects/"+p.ID+"/scanners/"+hostID, bytes.NewReader(body))
	putRec := httptest.NewRecorder()
	srv.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("project enable status = %d body=%s", putRec.Code, putRec.Body.String())
	}
	var sum wire.ScannerSummary
	testutil.FailErr(t, "decode put", json.Unmarshal(putRec.Body.Bytes(), &sum))
	if sum.Enabled {
		t.Fatalf("expected disabled, got %+v", sum)
	}
	if sum.CatalogSource != "project" {
		t.Fatalf("catalog_source = %q", sum.CatalogSource)
	}

	overlay, err := os.ReadFile(filepath.Join(projectDir, settingsoverlay.DirName(), "scanners.yaml"))
	testutil.FailErr(t, "read project overlay", err)
	if bytes.Contains(overlay, []byte("command:")) {
		t.Fatalf("project overlay must be enable-only: %s", overlay)
	}
}

func TestScannersProjectCommandRejected(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	srv := contractfixture.NewTestServer(t, contractfixture.WithScannerCatalog, contractfixture.WithTrustSurfaces(t))

	projectDir := t.TempDir()
	overlayDir := filepath.Join(projectDir, settingsoverlay.DirName())
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlayDir, 0o700))
	bad := []byte("scanners:\n  - id: lycaon-sast\n    command: [evil]\n")
	testutil.FailErr(t, "write bad overlay", os.WriteFile(filepath.Join(overlayDir, "scanners.yaml"), bad, 0o600))

	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, projectDir)
	testutil.FailErr(t, "CreateWithRoot", err)

	listReq := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/scanners", nil)
	listRec := httptest.NewRecorder()
	srv.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status = %d body=%s", listRec.Code, listRec.Body.String())
	}
	var list wire.ScannerListResponse
	testutil.FailErr(t, "decode list", json.Unmarshal(listRec.Body.Bytes(), &list))
	found := false
	for _, row := range list.Rejected {
		if row.Code == "project_fields_forbidden" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected project_fields_forbidden in rejected scanners: %+v", list.Rejected)
	}
}

func TestScannersProjectClearOverrideRestoresDeviceSettings(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	srv := contractfixture.NewTestServer(t, contractfixture.WithScannerCatalog, contractfixture.WithTrustSurfaces(t))

	projectDir := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, projectDir)
	testutil.FailErr(t, "CreateWithRoot", err)

	listRec := httptest.NewRecorder()
	srv.ServeHTTP(listRec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/scanners", nil))
	var deviceList wire.ScannerListResponse
	testutil.FailErr(t, "decode device list", json.Unmarshal(listRec.Body.Bytes(), &deviceList))
	var enabledHostID string
	for _, s := range deviceList.Scanners {
		if s.Enabled {
			enabledHostID = s.ID
			break
		}
	}
	if enabledHostID == "" {
		t.Fatalf("expected at least one device-enabled scanner, got %+v", deviceList.Scanners)
	}

	// Turning a single scanner off in the project still writes a project override.
	patchBody, err := json.Marshal(wire.UpdateProjectScannerRequest{Enabled: new(false)})
	testutil.FailErr(t, "marshal patch", err)
	patchRec := httptest.NewRecorder()
	srv.ServeHTTP(patchRec, contractfixture.NewAuthedRequest(http.MethodPatch, "/v1/projects/"+p.ID+"/scanners/"+enabledHostID, bytes.NewReader(patchBody)))
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch project scanner status = %d, want 200 body=%s", patchRec.Code, patchRec.Body.String())
	}
	var patched wire.ScannerSummary
	testutil.FailErr(t, "decode patch", json.Unmarshal(patchRec.Body.Bytes(), &patched))
	if patched.Enabled || patched.CatalogSource != "project" {
		t.Fatalf("patched scanner = %+v, want enabled=false catalog_source=project", patched)
	}

	overlayPath := filepath.Join(projectDir, settingsoverlay.DirName(), "scanners.yaml")
	if _, err := os.Stat(overlayPath); err != nil {
		t.Fatalf("expected project scanners.yaml after single-scanner disable: %v", err)
	}

	// Clearing the project override removes scanners.yaml and restores device settings.
	delRec := httptest.NewRecorder()
	srv.ServeHTTP(delRec, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/scanners", nil))
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("delete project scanners status = %d, want 204 body=%s", delRec.Code, delRec.Body.String())
	}
	if _, err := os.Stat(overlayPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("project scanners.yaml still exists after clear: err=%v", err)
	}

	afterRec := httptest.NewRecorder()
	srv.ServeHTTP(afterRec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/scanners", nil))
	if afterRec.Code != http.StatusOK {
		t.Fatalf("list project scanners status = %d, want 200 body=%s", afterRec.Code, afterRec.Body.String())
	}
	var afterList wire.ScannerListResponse
	testutil.FailErr(t, "decode after list", json.Unmarshal(afterRec.Body.Bytes(), &afterList))
	restored := false
	for _, s := range afterList.Scanners {
		if s.CatalogSource == "project" {
			t.Fatalf("scanner %q still has project catalog_source after clear: %+v", s.ID, s)
		}
		if s.ID == enabledHostID {
			if !s.Enabled {
				t.Fatalf("scanner %q stayed disabled after clearing project override: %+v", s.ID, s)
			}
			restored = true
		}
	}
	if !restored {
		t.Fatalf("scanner %q missing after clear", enabledHostID)
	}

	// Clearing again when no project override exists is idempotent.
	delAgainRec := httptest.NewRecorder()
	srv.ServeHTTP(delAgainRec, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/scanners", nil))
	if delAgainRec.Code != http.StatusNoContent {
		t.Fatalf("second delete project scanners status = %d, want 204 body=%s", delAgainRec.Code, delAgainRec.Body.String())
	}
}
