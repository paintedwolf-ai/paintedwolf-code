package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extensionstate"
	"github.com/lycaon/lycaon/internal/preflight"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func getPreflightReport(t *testing.T, handler http.Handler, token string) wire.PreflightReport {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/preflight", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/preflight status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var report wire.PreflightReport
	testutil.FailErr(t, "decode preflight report", json.Unmarshal(rec.Body.Bytes(), &report))
	return report
}

func findPreflightProbe(report wire.PreflightReport, id string) (wire.PreflightProbe, bool) {
	for _, probe := range report.Probes {
		if probe.ID == id {
			return probe, true
		}
	}
	return wire.PreflightProbe{}, false
}

func TestStartupDeliversExtensionRecoveryConflictUserNoticeOnceAndNotOnRestart(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph across two startups")
	const apiToken = "test-extension-recovery-token"
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", apiToken)

	cfg := testBuildConfig(t, t.TempDir())
	projectDir := t.TempDir()
	desiredPath := filepath.Join(projectDir, "extensions.yaml")
	lockPath := filepath.Join(projectDir, "extensions.lock.yaml")
	editedDesired := []byte("desired: user-edit-during-crash\n")
	stagedLock := []byte("lock: staged\n")
	testutil.FailErr(t, "write edited desired", os.WriteFile(desiredPath, editedDesired, 0o600))
	testutil.FailErr(t, "write staged lock", os.WriteFile(lockPath, stagedLock, 0o600))

	// Seed the real store with a project and an interrupted extension operation
	// whose desired file was edited in between.
	seedDB, err := db.Open(t.Context(), cfg.DBPath)
	testutil.FailErr(t, "open seed db", err)
	_, err = seedDB.ExecContext(t.Context(), `INSERT INTO projects(id, name, last_opened_at, created_at) VALUES('proj-1','P1','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "seed project", err)
	seedJournal := extensionstate.NewSQLJournal(seedDB)
	_, err = seedJournal.Begin(t.Context(), extensionstate.Operation{
		Scope:       wire.ExtensionsScopeProject,
		ProjectID:   "proj-1",
		ProjectDir:  projectDir,
		DesiredPath: desiredPath,
		LockPath:    lockPath,
		PrevDesired: []byte("desired: old\n"),
		NextDesired: []byte("desired: staged\n"),
		PrevLock:    []byte("lock: old\n"),
		NextLock:    stagedLock,
	})
	testutil.FailErr(t, "seed pending extension op", err)
	testutil.FailErr(t, "close seed db", seedDB.Close())

	// Startup 1: real Build runs startup recovery, settles the conflict, keeps
	// the user's file, and exposes the rendered user notice via GET /v1/preflight.
	app1, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "Build startup 1", err)
	gotDesired, readErr := os.ReadFile(desiredPath)
	testutil.FailErr(t, "read desired after startup 1", readErr)
	if string(gotDesired) != string(editedDesired) {
		_ = app1.Close()
		t.Fatalf("desired file overwritten on startup 1: got %q, want %q", gotDesired, editedDesired)
	}
	report1 := getPreflightReport(t, app1.Server.Handler(), apiToken)
	probe1, ok := findPreflightProbe(report1, preflight.ProbeExtensionRecovery)
	if !ok {
		_ = app1.Close()
		t.Fatalf("startup 1 preflight missing %q probe", preflight.ProbeExtensionRecovery)
	}
	if probe1.Status != string(preflight.StatusDegraded) || probe1.Code != preflight.CodeExtensionRecoveryConflict {
		_ = app1.Close()
		t.Fatalf("startup 1 probe = %+v, want status=degraded code=%s", probe1, preflight.CodeExtensionRecoveryConflict)
	}
	if probe1.Tier != wire.NoticeTierNonCatastrophic || probe1.Scope != wire.NoticeScopeApp {
		_ = app1.Close()
		t.Fatalf("startup 1 probe placement = tier:%q scope:%q, want non_catastrophic/app", probe1.Tier, probe1.Scope)
	}
	if strings.TrimSpace(probe1.Title) == "" || strings.TrimSpace(probe1.SuggestedAction) == "" {
		_ = app1.Close()
		t.Fatalf("startup 1 probe missing rendered copy: %+v", probe1)
	}
	if !strings.Contains(probe1.Message, "extensions.yaml") {
		_ = app1.Close()
		t.Fatalf("startup 1 notice message %q does not name kept file extensions.yaml", probe1.Message)
	}
	testutil.FailErr(t, "close startup 1", app1.Close())

	// Startup 2 (restart): the settled conflict row is closed, so GET /v1/preflight
	// reports extension_recovery as ok and does NOT repeat the notice.
	app2, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "Build startup 2", err)
	defer func() { _ = app2.Close() }()

	report2 := getPreflightReport(t, app2.Server.Handler(), apiToken)
	probe2, ok := findPreflightProbe(report2, preflight.ProbeExtensionRecovery)
	if !ok {
		t.Fatalf("startup 2 preflight missing %q probe", preflight.ProbeExtensionRecovery)
	}
	if probe2.Status != string(preflight.StatusOK) || probe2.Code != "" || probe2.Message != "" {
		t.Fatalf("restart repeated extension recovery notice: %+v", probe2)
	}
}
