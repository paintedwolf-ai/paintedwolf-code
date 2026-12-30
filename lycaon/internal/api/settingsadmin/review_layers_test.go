package settingsadmin

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHandleReviewSettingsLayeredSnapshotAndRevisionConflict(t *testing.T) {
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	rootDir := t.TempDir()
	proj, err := deps.Projects.Create(t.Context(), project.CreateParams{
		Roots: []project.AttachRootParams{{Path: rootDir, Label: "Work"}},
	})
	testutil.FailErr(t, "create project", err)

	testutil.FailErr(t, "PutGlobal", deps.Settings.Review.PutGlobal(settings.ReviewConfig{
		ReviewPaths: []settings.ContentReviewRule{{Tool: "edit", Path: "infra/**"}},
	}))
	testutil.FailErr(t, "PutProject", deps.Settings.Review.PutProject(rootDir, settings.ReviewConfig{
		ReviewPaths: []settings.ContentReviewRule{{Tool: "edit", Path: "src/a.ts"}},
	}))

	h := &Handler{
		Deps: Deps{
			Events:   deps.Events,
			Projects: deps.Projects,
			Sessions: deps.Sessions,
			Service:  deps.Settings,
		},
		responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)},
	}

	// 1. GET returns effective review_paths plus owned, inherited, and revision from one snapshot.
	wGet := httptest.NewRecorder()
	h.HandleGetReview(wGet, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/settings/review?project_id="+proj.ID, nil))
	if wGet.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200; body=%s", wGet.Code, wGet.Body.String())
	}
	var got wire.ReviewSettingsResponse
	testutil.FailErr(t, "decode GET", json.Unmarshal(wGet.Body.Bytes(), &got))
	if len(got.OwnedReviewPaths) != 1 || got.OwnedReviewPaths[0].Path != "src/a.ts" || got.Revision == "" {
		t.Fatalf("GET owned/revision = (%+v, %q)", got.OwnedReviewPaths, got.Revision)
	}
	if len(got.InheritedReviewPaths) == 0 || got.InheritedReviewPaths[len(got.InheritedReviewPaths)-1].Rule.Path != "infra/**" {
		t.Fatalf("GET inherited = %+v, want global infra/**", got.InheritedReviewPaths)
	}

	// 2. Concurrent PATCH advances revision.
	wConcurrent := httptest.NewRecorder()
	reqConcurrent := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/v1/settings/review?project_id="+proj.ID,
		strings.NewReader(`{"review_paths":[{"tool":"edit","path":"src/concurrent.ts"}],"expected_revision":"`+got.Revision+`"}`))
	reqConcurrent.Header.Set("Content-Type", "application/json")
	h.HandleUpdateReview(wConcurrent, reqConcurrent)
	if wConcurrent.Code != http.StatusOK {
		t.Fatalf("concurrent PATCH status = %d, want 200; body=%s", wConcurrent.Code, wConcurrent.Body.String())
	}
	var afterConcurrent wire.ReviewSettingsResponse
	testutil.FailErr(t, "decode concurrent PATCH", json.Unmarshal(wConcurrent.Body.Bytes(), &afterConcurrent))
	if afterConcurrent.Revision == got.Revision {
		t.Fatalf("concurrent PATCH did not advance revision (%q)", afterConcurrent.Revision)
	}

	// 3. Stale PATCH with old expected_revision is refused with 409 source_write_conflict.
	wStale := httptest.NewRecorder()
	reqStale := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/v1/settings/review?project_id="+proj.ID,
		strings.NewReader(`{"review_paths":[{"tool":"edit","path":"src/b.ts"}],"expected_revision":"`+got.Revision+`"}`))
	reqStale.Header.Set("Content-Type", "application/json")
	h.HandleUpdateReview(wStale, reqStale)
	if wStale.Code != http.StatusConflict {
		t.Fatalf("stale PATCH status = %d, want 409; body=%s", wStale.Code, wStale.Body.String())
	}
	var errResp wire.ErrorResponse
	testutil.FailErr(t, "decode stale error", json.Unmarshal(wStale.Body.Bytes(), &errResp))
	if errResp.Code != wire.ApiErrorCodeSourceWriteConflict {
		t.Fatalf("stale PATCH code = %q, want source_write_conflict", errResp.Code)
	}

	// 4. Fresh PATCH with current expected_revision succeeds with 200.
	wFresh := httptest.NewRecorder()
	reqFresh := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/v1/settings/review?project_id="+proj.ID,
		strings.NewReader(`{"review_paths":[{"tool":"edit","path":"src/b.ts"}],"expected_revision":"`+afterConcurrent.Revision+`"}`))
	reqFresh.Header.Set("Content-Type", "application/json")
	h.HandleUpdateReview(wFresh, reqFresh)
	if wFresh.Code != http.StatusOK {
		t.Fatalf("fresh PATCH status = %d, want 200; body=%s", wFresh.Code, wFresh.Body.String())
	}
}
