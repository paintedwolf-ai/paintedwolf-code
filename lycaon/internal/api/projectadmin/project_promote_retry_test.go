package projectadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// N551: retrying a stopped save after Cancel already finished must fail with
// promotion_conflict instead of starting a new save to the folder.
func TestPromoteRetryAfterCancelDoesNotStartNewSave(t *testing.T) {
	ctx := t.Context()
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	registry := projecttest.NewRegistry(t)
	draft, err := registry.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	testutil.FailErr(t, "seed draft", os.WriteFile(filepath.Join(draft.Roots[0].Path, "note.txt"), []byte("keep"), 0o600))
	dest := t.TempDir()

	// Create and cancel a promotion, capturing its promotion_id.
	engine := project.NewPromotionEngine(registry, nil)
	promo, err := engine.Create(ctx, draft.ID, dest, false)
	testutil.FailErr(t, "create promotion", err)
	if promo.ID == "" {
		t.Fatal("created promotion has empty ID")
	}
	_, err = engine.Cancel(ctx, draft.ID)
	testutil.FailErr(t, "cancel promotion", err)

	handler := &Promotion{
		Registry:  registry,
		responses: &httpio.Responder{},
	}
	router := chi.NewRouter()
	router.Post("/projects/{id}/promotion", handler.HandlePromoteProject)

	body, err := json.Marshal(wire.PromoteProjectRequest{
		RootPath:    dest,
		InitGit:     false,
		PromotionID: promo.ID,
	})
	testutil.FailErr(t, "marshal retry request", err)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/projects/"+draft.ID+"/promotion", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	var failure wire.ErrorResponse
	testutil.FailErr(t, "decode error response", json.Unmarshal(rec.Body.Bytes(), &failure))
	if rec.Code != wire.ApiErrorCodePromotionConflict.HTTPStatus() || failure.Code != wire.ApiErrorCodePromotionConflict {
		t.Fatalf("retry after cancel = %d %+v want %s", rec.Code, failure, wire.ApiErrorCodePromotionConflict)
	}
	after, err := registry.Get(context.Background(), draft.ID)
	testutil.FailErr(t, "get project after refused retry", err)
	if !after.IsDraft || after.Promotion != nil {
		t.Fatalf("project must remain an uncanceled draft with no active promotion, got isDraft=%v promo=%+v", after.IsDraft, after.Promotion)
	}
	entries, err := os.ReadDir(dest)
	testutil.FailErr(t, "read dest", err)
	if len(entries) != 0 {
		t.Fatalf("dest folder should still be empty after refused retry, got %d entries", len(entries))
	}
}
