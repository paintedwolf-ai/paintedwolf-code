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
	if len(got.InheritedReviewPaths) == 0 || got.InheritedReviewPaths[len(got.InheritedReviewPaths)-1].Path != "infra/**" {
		t.Fatalf("GET inherited = %+v, want global infra/**", got.InheritedReviewPaths)
	}

	// 2. Concurrent skip-path advances revision.
	wSkip := httptest.NewRecorder()
	reqSkip := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/settings/review/skip-path?project_id="+proj.ID,
		strings.NewReader(`{"path":"src/a.ts","tool":"edit","mode":"day"}`))
	reqSkip.Header.Set("Content-Type", "application/json")
	h.HandleSkipReviewPath(wSkip, reqSkip)
	if wSkip.Code != http.StatusOK {
		t.Fatalf("skip-path status = %d, want 200; body=%s", wSkip.Code, wSkip.Body.String())
	}
	var afterSkip wire.ReviewSettingsResponse
	testutil.FailErr(t, "decode skip", json.Unmarshal(wSkip.Body.Bytes(), &afterSkip))
	if afterSkip.Revision == got.Revision {
		t.Fatalf("skip-path did not advance revision (%q)", afterSkip.Revision)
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
		strings.NewReader(`{"review_paths":[{"tool":"edit","path":"src/b.ts"}],"expected_revision":"`+afterSkip.Revision+`"}`))
	reqFresh.Header.Set("Content-Type", "application/json")
	h.HandleUpdateReview(wFresh, reqFresh)
	if wFresh.Code != http.StatusOK {
		t.Fatalf("fresh PATCH status = %d, want 200; body=%s", wFresh.Code, wFresh.Body.String())
	}
}
