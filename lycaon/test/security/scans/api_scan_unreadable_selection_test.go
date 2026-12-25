package scans

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/security"
	"github.com/lycaon/lycaon/test/wiring"
)

// A broken scanner file in a project is no selection: a new project scans
// nothing and says why, and a known one goes on with the scanners it had.
func TestAPIUnreadableScannerSelection(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithBundledScanners())
	projectDir := t.TempDir()
	settings := scancatalog.ProjectScannersPath(projectDir)
	testutil.FailErr(t, "create settings folder", os.MkdirAll(filepath.Dir(settings), 0o755))
	write := func(body string) {
		t.Helper()
		testutil.FailErr(t, "write scanner settings", os.WriteFile(settings, []byte(body), 0o600))
	}
	const broken = "scanners:\n\t- id: lycaon-secrets\n"
	write(broken)
	project := security.CreateProjectHTTP(t, h.Server, projectDir)
	testutil.FailErr(t, "settle project attachment", h.Server.WaitForBackground(t.Context()))

	overview := func() wire.SecurityOverview {
		t.Helper()
		w := httptest.NewRecorder()
		h.Server.ServeHTTP(w, security.AuthedRequest(t, http.MethodGet, "/v1/projects/"+project.ID+"/security", nil))
		var out wire.SecurityOverview
		testutil.FailErr(t, "decode security overview", json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	scan := func() *httptest.ResponseRecorder {
		t.Helper()
		req := security.AuthedRequest(t, http.MethodPost, "/v1/projects/"+project.ID+"/scans", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.Server.ServeHTTP(w, req)
		return w
	}
	const file = "scanners.yaml"

	if got := overview(); len(got.Scanners) != 0 || !strings.Contains(got.SelectionUnread, file) {
		t.Errorf("overview of a new project = %+v, want no scanner and the file", got)
	}
	if w := scan(); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), file) {
		t.Errorf("scan by hand = %d %s, want a conflict that names the file", w.Code, w.Body.String())
	}
	_, err := h.ToolRegistry.Run(t.Context(), "scan_pack", map[string]any{
		"categories": []any{string(wire.ScanCategorySecret)},
	}, security.SecurityToolContext("sess-1", projectDir, "coordinator"))
	if err == nil || !strings.Contains(err.Error(), "SCAN_PACK_NO_HOST_ENGINE") || !strings.Contains(err.Error(), file) {
		t.Errorf("scan_pack = %v, want a rejection that names the file", err)
	}

	write("scanners: []\n")
	if w := scan(); w.Code != http.StatusAccepted {
		t.Fatalf("scan by hand after the repair = %d %s", w.Code, w.Body.String())
	}
	before := overview()
	if before.SelectionUnread != "" || len(before.Scanners) == 0 {
		t.Fatalf("overview after the repair = %+v, want the scanners", before)
	}
	const off = "lycaon-secrets"
	req := security.AuthedRequest(t, http.MethodPatch, "/v1/projects/"+project.ID+"/scanners/"+off, strings.NewReader(`{"enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("turn %s off = %d %s", off, w.Code, w.Body.String())
	}
	before = overview()
	write(broken)
	if got := overview(); len(got.Scanners) != len(before.Scanners) || !strings.Contains(got.SelectionUnread, file) {
		t.Errorf("overview with a file broken again = %+v, want the %d scanners and the file", got, len(before.Scanners))
	}
}
