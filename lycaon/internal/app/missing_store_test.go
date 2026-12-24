package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/testutil"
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
