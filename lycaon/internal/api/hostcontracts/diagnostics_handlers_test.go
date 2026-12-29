package hostcontracts

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDiagnosticsExportRouteReturnsRedactedArchive(t *testing.T) {
	sessionFixture := storetest.New(t)

	dataDir := t.TempDir()
	const configSecret = "route-config-provider-secret"
	const logSecret = "route-log-provider-secret"
	for name, body := range map[string]string{
		"settings.yaml":        "OPENAI_API_KEY: " + configSecret + "\nposture: balanced\n",
		"engine.log":           "starting\nGEMINI_API_KEY=" + logSecret + "\nfailed\n",
		"credential-vault.age": "excluded-secret\n",
	} {
		err := os.WriteFile(filepath.Join(dataDir, name), []byte(body), 0o600)
		testutil.FailErr(t, "write diagnostics route fixture "+name, err)
	}

	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{

		Store: sessionFixture, Projects: project.NewSQLRegistry(sessionFixture.DB())}, Storage: hostapi.StorageDependencies{
		ModuleRoot: configlayout.FindModuleRoot(), DataDir: dataDir}}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)
	req := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/diagnostics/export", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("diagnostics export status = %d body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/zip" {
		t.Fatalf("content type = %q want application/zip", got)
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.Contains(got, "painted-wolf-code-diagnostics-") {
		t.Fatalf("content disposition = %q missing archive filename", got)
	}
	for _, secret := range []string{configSecret, logSecret, "excluded-secret"} {
		if bytes.Contains(rec.Body.Bytes(), []byte(secret)) {
			t.Fatalf("HTTP diagnostics archive leaked %q", secret)
		}
	}

	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	testutil.FailErr(t, "open HTTP diagnostics archive", err)
	entries := make(map[string]string, len(zr.File))
	for _, file := range zr.File {
		rc, openErr := file.Open()
		testutil.FailErr(t, "open HTTP diagnostics entry "+file.Name, openErr)
		var buf bytes.Buffer
		_, readErr := buf.ReadFrom(rc)
		_ = rc.Close()
		testutil.FailErr(t, "read HTTP diagnostics entry "+file.Name, readErr)
		entries[file.Name] = buf.String()
	}
	for _, want := range []string{"manifest.json", "health.json", "preflight.json", "config/settings.yaml", "logs/engine.log"} {
		content, ok := entries[want]
		if !ok || strings.TrimSpace(content) == "" {
			t.Fatalf("HTTP diagnostics archive missing or empty %q: %v", want, entries)
		}
	}
	for name, content := range entries {
		for _, secret := range []string{configSecret, logSecret, "excluded-secret"} {
			if strings.Contains(name, secret) || strings.Contains(content, secret) {
				t.Fatalf("HTTP diagnostics archive entry %q leaked %q", name, secret)
			}
		}
	}
	if _, ok := entries["config/credential-vault.age"]; ok {
		t.Fatal("HTTP diagnostics archive included the credential vault")
	}
}
