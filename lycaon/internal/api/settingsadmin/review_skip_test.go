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

func TestHandleSkipReviewPathHTTPContract(t *testing.T) {
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	rootDir := t.TempDir()
	proj, err := deps.Projects.Create(t.Context(), project.CreateParams{
		Roots: []project.AttachRootParams{{Path: rootDir, Label: "Work"}},
	})
	testutil.FailErr(t, "create project", err)

	testutil.FailErr(t, "PutProject", deps.Settings.Review.PutProject(rootDir, settings.ReviewConfig{
		ReviewPaths: []settings.ContentReviewRule{
			{Tool: "edit", Path: "src/a.ts"},
			{Tool: "edit", Path: "src/b.ts"},
			{Tool: "edit", Path: "protected/**"},
		},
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

	// 1. Valid day skip returns 200 and pauses only src/a.ts.
	reqDay := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/settings/review/skip-path?project_id="+proj.ID,
		strings.NewReader(`{"path":"src/a.ts","tool":"edit","mode":"day"}`))
	reqDay.Header.Set("Content-Type", "application/json")
	wDay := httptest.NewRecorder()
	h.HandleSkipReviewPath(wDay, reqDay)
	if wDay.Code != http.StatusOK {
		t.Fatalf("day skip status = %d, want 200; body=%s", wDay.Code, wDay.Body.String())
	}
	var resp wire.ReviewSettingsResponse
	testutil.FailErr(t, "decode day response", json.Unmarshal(wDay.Body.Bytes(), &resp))
	if len(resp.ReviewPaths) != 3 || resp.ReviewPaths[0].DisabledUntilAt == nil || resp.ReviewPaths[1].DisabledUntilAt != nil {
		t.Fatalf("day skip rules = %+v, want only src/a.ts paused", resp.ReviewPaths)
	}

	// 2. Broad-covered path returns 400 invalid_request without mutating rules.
	reqBroad := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/settings/review/skip-path?project_id="+proj.ID,
		strings.NewReader(`{"path":"protected/x.ts","tool":"edit","mode":"always"}`))
	reqBroad.Header.Set("Content-Type", "application/json")
	wBroad := httptest.NewRecorder()
	h.HandleSkipReviewPath(wBroad, reqBroad)
	if wBroad.Code != http.StatusBadRequest {
		t.Fatalf("broad skip status = %d, want 400; body=%s", wBroad.Code, wBroad.Body.String())
	}

	// 3. Malformed JSON returns 400.
	reqBad := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/settings/review/skip-path?project_id="+proj.ID,
		strings.NewReader(`{bad`))
	reqBad.Header.Set("Content-Type", "application/json")
	wBad := httptest.NewRecorder()
	h.HandleSkipReviewPath(wBad, reqBad)
	if wBad.Code != http.StatusBadRequest {
		t.Fatalf("bad json status = %d, want 400; body=%s", wBad.Code, wBad.Body.String())
	}

	// 4. Valid always skip removes src/a.ts and preserves src/b.ts and protected/**.
	reqAlways := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/settings/review/skip-path?project_id="+proj.ID,
		strings.NewReader(`{"path":"src/a.ts","tool":"edit","mode":"always"}`))
	reqAlways.Header.Set("Content-Type", "application/json")
	wAlways := httptest.NewRecorder()
	h.HandleSkipReviewPath(wAlways, reqAlways)
	if wAlways.Code != http.StatusOK {
		t.Fatalf("always skip status = %d, want 200; body=%s", wAlways.Code, wAlways.Body.String())
	}
	var after wire.ReviewSettingsResponse
	testutil.FailErr(t, "decode always response", json.Unmarshal(wAlways.Body.Bytes(), &after))
	if len(after.ReviewPaths) != 2 || after.ReviewPaths[0].Path != "src/b.ts" {
		t.Fatalf("after always = %+v, want [src/b.ts, protected/**]", after.ReviewPaths)
	}
}
