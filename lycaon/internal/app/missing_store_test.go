package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/scanning"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestMissingStoreOffersRecoveryAndStartFreshKeepsACopy(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	t.Setenv("LYCAON_TEST", "1")
	cfg := recoveryTestConfig(t)
	rel := filepath.Join("drafts", "project-1", "notes.md")
	draft := filepath.Join(filepath.Dir(cfg.DBPath), rel)
	testutil.FailErr(t, "create draft", os.MkdirAll(filepath.Dir(draft), 0o700))
	testutil.FailErr(t, "write draft", os.WriteFile(draft, []byte("draft"), 0o600))

	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "build without a store", err)
	if body := getHealth(t, app.Server); body["status"] != "recovery" || body["recovery_reason"] != "integrity_failed" {
		t.Fatalf("health = %#v", body)
	}
	if _, err := os.Stat(cfg.DBPath); !os.IsNotExist(err) {
		t.Fatalf("a store was created over the draft: %v", err)
	}
	if body, err := os.ReadFile(draft); err != nil || string(body) != "draft" {
		t.Fatalf("draft = %q, %v", body, err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/store/reset", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	app.Server.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("start fresh = %d %s", w.Code, w.Body.String())
	}
	testutil.FailErr(t, "close recovery", app.Close())

	app, err = Build(t.Context(), cfg)
	testutil.FailErr(t, "build after start fresh", err)
	t.Cleanup(func() { _ = app.Close() })
	if body := getHealth(t, app.Server); body["status"] != "ok" {
		t.Fatalf("health after start fresh = %#v", body)
	}
	copies, err := filepath.Glob(filepath.Join(filepath.Dir(cfg.DBPath), ".restore-*", rel))
	testutil.FailErr(t, "find recovery copy", err)
	if len(copies) != 1 {
		t.Fatalf("recovery copies of the draft = %v, want one", copies)
	}
}

// A start and the daily clean-up delete a project's folders only to finish a removal
// that was recorded. What the store does not list proves nothing: a draft may have been
// created after the list was read, or the store may be older than the files.
func TestStartFinishesRecordedRemovalsAndKeepsEverythingElse(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	t.Setenv("LYCAON_TEST", "1")
	cfg := recoveryTestConfig(t)
	dir := filepath.Dir(cfg.DBPath)
	t.Setenv(configdir.EnvConfigDir, dir)
	work := func(folder string) string {
		testutil.FailErr(t, "create "+folder, os.MkdirAll(folder, 0o700))
		path := filepath.Join(folder, "notes.md")
		testutil.FailErr(t, "write work", os.WriteFile(path, []byte("work"), 0o600))
		return path
	}

	database, err := db.Open(cfg.DBPath)
	testutil.FailErr(t, "create the store", err)
	registry := project.NewSQLRegistry(database)
	deleted, err := registry.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create the draft to delete", err)
	draft, err := registry.Create(t.Context(), project.CreateParams{Draft: true})
	testutil.FailErr(t, "create a draft", err)
	saved := filepath.Join(enginepaths.DraftsRootUnder(dir), "saved by hand")
	kept := []string{
		work(draft.Roots[0].Path), work(saved),
		work(filepath.Join(enginepaths.DraftsRootUnder(dir), uuid.NewString())),
		work(project.HostDataDir(dir, uuid.NewString())),
	}
	_, err = registry.Create(t.Context(), project.CreateParams{Name: "saved", Roots: []project.AttachRootParams{{Path: saved}}})
	testutil.FailErr(t, "save a project in the drafts folder", err)
	gone := []string{work(deleted.Roots[0].Path), work(project.HostDataDir(dir, deleted.ID))}

	// The host stopped after it deleted the project and before it deleted the files.
	removal := wire.ProjectRemovalResult{OperationID: uuid.NewString(), ProjectID: deleted.ID, ProjectState: "unknown", ManagedFilesState: wire.ManagedFilesStatePending}
	result, err := json.Marshal(removal)
	testutil.FailErr(t, "encode removal", err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO project_removals(operation_id, project_id, request_json, result_json, created_at) VALUES(?,?,'{}',?,'2026-01-01T00:00:00Z')`, removal.OperationID, deleted.ID, string(result))
	testutil.FailErr(t, "record removal", err)
	testutil.FailErr(t, "prepare removal", projectremoval.ManagedFiles{DataDir: dir, Projects: registry}.Prepare(t.Context(), deleted, removal.OperationID))
	testutil.FailErr(t, "delete the project", registry.Delete(t.Context(), deleted.ID))
	testutil.FailErr(t, "stop", database.Close())

	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "start", err)
	t.Cleanup(func() { _ = app.Close() })
	testutil.FailErr(t, "finish start work", app.Server.WaitForBackground(t.Context()))
	builder := &serveBuilder{scanning: &scanning.Runtime{}, storage: persistence.Runtime{
		Database: app.resources.db, Directory: dir, Path: cfg.DBPath, Projects: project.NewSQLRegistry(app.resources.db),
	}}
	testutil.FailErr(t, "clean up", reconcileStoreCoupledStorage(builder, t.Context()))
	for _, path := range kept {
		if body, err := os.ReadFile(path); err != nil || string(body) != "work" {
			t.Errorf("work at %s = %q, %v", path, body, err)
		}
	}
	for _, path := range gone {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("files of the deleted project remain at %s: %v", path, err)
		}
	}
}
