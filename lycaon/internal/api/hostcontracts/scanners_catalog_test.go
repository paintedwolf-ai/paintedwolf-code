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
	"github.com/lycaon/lycaon/internal/configlayout"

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

func TestScannersProjectResetFollowsDeviceChanges(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	srv := contractfixture.NewTestServer(t, contractfixture.WithScannerCatalog, contractfixture.WithTrustSurfaces(t))

	projectDir := t.TempDir()
	overlayDir := filepath.Join(projectDir, settingsoverlay.DirName())
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlayDir, 0o700))
	unrelatedPath := filepath.Join(overlayDir, "unrelated.yaml")
	testutil.FailErr(t, "write unrelated", os.WriteFile(unrelatedPath, []byte("keep: true\n"), 0o600))

	p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, projectDir)
	testutil.FailErr(t, "CreateWithRoot", err)

	listRec := httptest.NewRecorder()
	srv.ServeHTTP(listRec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/scanners", nil))
	var deviceList wire.ScannerListResponse
	testutil.FailErr(t, "decode device list", json.Unmarshal(listRec.Body.Bytes(), &deviceList))
	if len(deviceList.Scanners) == 0 {
		t.Fatal("expected host scanners")
	}
	hostID := deviceList.Scanners[0].ID
	initialEnabled := deviceList.Scanners[0].Enabled

	// Explicit project disable writes a project overlay.
	patchBody, err := json.Marshal(wire.UpdateProjectScannerRequest{Enabled: new(!initialEnabled)})
	testutil.FailErr(t, "marshal patch", err)
	patchRec := httptest.NewRecorder()
	srv.ServeHTTP(patchRec, contractfixture.NewAuthedRequest(http.MethodPatch, "/v1/projects/"+p.ID+"/scanners/"+hostID, bytes.NewReader(patchBody)))
	if patchRec.Code != http.StatusOK {
		t.Fatalf("project patch status = %d body=%s", patchRec.Code, patchRec.Body.String())
	}

	// Single atomic Follow-device reset clears scanners.yaml and preserves unrelated config.
	resetRec := httptest.NewRecorder()
	srv.ServeHTTP(resetRec, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/scanners", nil))
	if resetRec.Code != http.StatusNoContent {
		t.Fatalf("project reset status = %d body=%s", resetRec.Code, resetRec.Body.String())
	}
	afterResetRec := httptest.NewRecorder()
	srv.ServeHTTP(afterResetRec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/scanners", nil))
	if afterResetRec.Code != http.StatusOK {
		t.Fatalf("project list after reset status = %d body=%s", afterResetRec.Code, afterResetRec.Body.String())
	}
	var afterReset wire.ScannerListResponse
	testutil.FailErr(t, "decode after reset", json.Unmarshal(afterResetRec.Body.Bytes(), &afterReset))
	for _, s := range afterReset.Scanners {
		if s.CatalogSource == "project" {
			t.Fatalf("expected project overrides cleared, got %+v", s)
		}
		if s.ID == hostID && s.Enabled != initialEnabled {
			t.Fatalf("expected restored device enabled=%v, got %v", initialEnabled, s.Enabled)
		}
	}
	if _, err := os.Stat(filepath.Join(overlayDir, "scanners.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected project scanners.yaml removed, stat err=%v", err)
	}
	unrelatedData, err := os.ReadFile(unrelatedPath)
	testutil.FailErr(t, "read unrelated", err)
	if string(unrelatedData) != "keep: true\n" {
		t.Fatalf("unrelated config modified: %q", string(unrelatedData))
	}

	// Device changes after reset propagate immediately to the project view.
	altID := "custom-sast-alt"
	runtimePolicy := wire.ScanRuntimePolicy{SoftLimitMs: 900000, HardLimitMs: 0, CPUUnits: 1, Parallelism: 1}
	createBody, err := json.Marshal(wire.CreateCustomScannerRequest{
		Source:       "custom",
		ID:           altID,
		Engine:       "alt",
		ScopeKind:    string(scancatalog.ScopeSourceDriver),
		Command:      []string{"true", scancatalog.ArgTokenScanTarget},
		OutputParser: "sarif",
		Categories:   []string{"sast"},
		Runtime:      &runtimePolicy,
	})
	testutil.FailErr(t, "marshal create custom", err)
	createRec := httptest.NewRecorder()
	srv.ServeHTTP(createRec, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/scanners", bytes.NewReader(createBody)))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create alt scanner status = %d body=%s", createRec.Code, createRec.Body.String())
	}
	slotBody, err := json.Marshal(wire.SelectScannerSlotRequest{ScannerID: altID})
	testutil.FailErr(t, "marshal slot replace", err)
	slotRec := httptest.NewRecorder()
	srv.ServeHTTP(slotRec, contractfixture.NewAuthedRequest(http.MethodPut, "/v1/scanners/slots/sast", bytes.NewReader(slotBody)))
	if slotRec.Code != http.StatusOK {
		t.Fatalf("replace slot status = %d body=%s", slotRec.Code, slotRec.Body.String())
	}
	projListRec := httptest.NewRecorder()
	srv.ServeHTTP(projListRec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/scanners", nil))
	if projListRec.Code != http.StatusOK {
		t.Fatalf("project list status = %d body=%s", projListRec.Code, projListRec.Body.String())
	}
	var afterDeviceChange wire.ScannerListResponse
	testutil.FailErr(t, "decode project list", json.Unmarshal(projListRec.Body.Bytes(), &afterDeviceChange))
	sawAltEnabled := false
	for _, s := range afterDeviceChange.Scanners {
		if s.CatalogSource == "project" {
			t.Fatalf("expected no project overlay after device change, got %+v", s)
		}
		if s.ID == altID && s.Enabled {
			sawAltEnabled = true
		}
	}
	if !sawAltEnabled {
		t.Fatalf("expected project to follow device slot change to %q, got %+v", altID, afterDeviceChange.Scanners)
	}

	// Resetting again with no overlay is idempotent.
	secondResetRec := httptest.NewRecorder()
	srv.ServeHTTP(secondResetRec, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/scanners", nil))
	if secondResetRec.Code != http.StatusNoContent {
		t.Fatalf("second reset status = %d body=%s", secondResetRec.Code, secondResetRec.Body.String())
	}
}

func TestScannersProjectResetRefusesInvalidOrUnrecognizedOverlay(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	srv := contractfixture.NewTestServer(t, contractfixture.WithScannerCatalog, contractfixture.WithTrustSurfaces(t))

	cases := []struct {
		name    string
		content string
	}{
		{
			name:    "forbidden scanner command field",
			content: "scanners:\n  - id: lycaon-sast\n    command: [evil]\n",
		},
		{
			name:    "zero-valued forbidden command slice",
			content: "scanners:\n  - id: lycaon-sast\n    enabled: false\n    command: []\n",
		},
		{
			name:    "zero-valued forbidden engine string",
			content: "scanners:\n  - id: lycaon-sast\n    enabled: false\n    engine: \"\"\n",
		},
		{
			name:    "blank scanner id",
			content: "scanners:\n  - id: \"   \"\n    enabled: false\n",
		},
		{
			name:    "missing enabled flag",
			content: "scanners:\n  - id: lycaon-sast\n",
		},
		{
			name:    "unrecognized top-level key",
			content: "scanners:\n  - id: lycaon-sast\n    enabled: false\nextra_policy: true\n",
		},
		{
			name:    "unrecognized row field",
			content: "scanners:\n  - id: lycaon-sast\n    enabled: false\n    unknown_flag: true\n",
		},
		{
			name:    "malformed yaml",
			content: "scanners: [\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projectDir := t.TempDir()
			overlayDir := filepath.Join(projectDir, settingsoverlay.DirName())
			testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlayDir, 0o700))
			overlayPath := filepath.Join(overlayDir, "scanners.yaml")
			testutil.FailErr(t, "write overlay", os.WriteFile(overlayPath, []byte(tc.content), 0o600))

			p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, projectDir)
			testutil.FailErr(t, "CreateWithRoot", err)

			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/scanners", nil))
			if rec.Code == http.StatusNoContent || rec.Code < 400 || rec.Code >= 500 {
				t.Fatalf("reset status = %d want 4xx refusal body=%s", rec.Code, rec.Body.String())
			}

			after, err := os.ReadFile(overlayPath)
			testutil.FailErr(t, "read preserved overlay", err)
			if string(after) != tc.content {
				t.Fatalf("overlay altered on refusal: got %q want %q", string(after), tc.content)
			}
		})
	}
}

func TestScannersProjectResetDoesNotActOnCWDForMissingOrInvalidProjectRoot(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")
	home := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, home)
	srv := contractfixture.NewTestServer(t, contractfixture.WithScannerCatalog, contractfixture.WithTrustSurfaces(t))

	cwdDir := t.TempDir()
	t.Chdir(cwdDir)
	cwdOverlayDir := filepath.Join(cwdDir, settingsoverlay.DirName())
	testutil.FailErr(t, "mkdir cwd overlay", os.MkdirAll(cwdOverlayDir, 0o700))
	cwdOverlayPath := filepath.Join(cwdOverlayDir, "scanners.yaml")
	cwdSentinel := "scanners:\n  - id: lycaon-sast\n    enabled: false\n"
	testutil.FailErr(t, "write cwd overlay", os.WriteFile(cwdOverlayPath, []byte(cwdSentinel), 0o600))

	// Missing project ID returns 404 and leaves cwd untouched.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/missing-project-id/scanners", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing project reset status = %d want 404 body=%s", rec.Code, rec.Body.String())
	}

	// Direct store calls with empty or relative project root refuse without touching cwd.
	store := scancatalog.NewCatalogStore(configlayout.FindModuleRoot(), home, nil)
	for _, badRoot := range []string{"", "   ", ".", "relative/project"} {
		err := store.ClearProjectScannerOverrides(t.Context(), badRoot)
		if err == nil {
			t.Fatalf("ClearProjectScannerOverrides(%q) succeeded, want refusal", badRoot)
		}
		var storeErr *scancatalog.CatalogStoreError
		if !errors.As(err, &storeErr) || storeErr.Code != scancatalog.RejectInvalidEntry {
			t.Fatalf("ClearProjectScannerOverrides(%q) err = %v, want RejectInvalidEntry", badRoot, err)
		}
	}

	after, err := os.ReadFile(cwdOverlayPath)
	testutil.FailErr(t, "read cwd overlay", err)
	if string(after) != cwdSentinel {
		t.Fatalf("cwd overlay altered: got %q want %q", string(after), cwdSentinel)
	}
}

func TestScannersProjectStorePreservesTrailingSpaceRootWithoutRetargetingSibling(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")
	home := t.TempDir()
	t.Setenv(configdir.EnvConfigDir, home)
	srv := contractfixture.NewTestServer(t, contractfixture.WithScannerCatalog, contractfixture.WithTrustSurfaces(t))

	listRec := httptest.NewRecorder()
	srv.ServeHTTP(listRec, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/scanners", nil))
	var deviceList wire.ScannerListResponse
	testutil.FailErr(t, "decode device list", json.Unmarshal(listRec.Body.Bytes(), &deviceList))
	if len(deviceList.Scanners) == 0 {
		t.Fatal("expected host scanners")
	}
	hostID := deviceList.Scanners[0].ID

	parent := t.TempDir()
	siblingDir := filepath.Join(parent, "proj")
	spacedDir := siblingDir + " "
	for _, d := range []string{siblingDir, spacedDir} {
		testutil.FailErr(t, "mkdir project dir", os.MkdirAll(filepath.Join(d, settingsoverlay.DirName()), 0o700))
	}
	siblingOverlayPath := filepath.Join(siblingDir, settingsoverlay.DirName(), "scanners.yaml")
	siblingSentinel := "scanners:\n  - id: " + hostID + "\n    enabled: false\n"
	testutil.FailErr(t, "write sibling overlay", os.WriteFile(siblingOverlayPath, []byte(siblingSentinel), 0o600))

	store := scancatalog.NewCatalogStore(configlayout.FindModuleRoot(), home, nil)
	if err := store.SetProjectScannerEnabled(t.Context(), spacedDir, hostID, false); err != nil {
		t.Fatalf("SetProjectScannerEnabled(spacedDir) err = %v", err)
	}
	spacedOverlayPath := filepath.Join(spacedDir, settingsoverlay.DirName(), "scanners.yaml")
	if _, err := os.Stat(spacedOverlayPath); err != nil {
		t.Fatalf("expected spacedDir overlay written, stat err = %v", err)
	}

	if err := store.ClearProjectScannerOverrides(t.Context(), spacedDir); err != nil {
		t.Fatalf("ClearProjectScannerOverrides(spacedDir) err = %v", err)
	}
	if _, err := os.Stat(spacedOverlayPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected spacedDir overlay removed, stat err = %v", err)
	}

	afterSibling, err := os.ReadFile(siblingOverlayPath)
	testutil.FailErr(t, "read sibling overlay", err)
	if string(afterSibling) != siblingSentinel {
		t.Fatalf("sibling overlay altered when targeting trailing-space root: got %q want %q", string(afterSibling), siblingSentinel)
	}
}
