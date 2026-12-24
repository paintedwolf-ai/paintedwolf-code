package settingsadmin

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
)

// A project save writes what the project chose. A value it only inherits stays
// out of its file, so a later change below still reaches the project.
func TestProjectSaveWritesOnlyItsOwnLayer(t *testing.T) {
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	off, on := false, true
	testutil.FailErr(t, "store device review", deps.Settings.Review.UpdateGlobal(testutil.SetTo(settings.ReviewConfig{
		ReviewPaths: []settings.ContentReviewRule{{Path: "device/**"}},
	})))
	testutil.FailErr(t, "store device approvals", deps.Settings.Approvals.UpdateGlobal(testutil.SetTo(settings.ApprovalConfig{
		Posture: gate.PostureStrict, AIRationale: &off, NeverAsk: &on,
		Rules: []settings.ApprovalRule{{Category: settings.ApprovalCategoryCommand, Pattern: "device *", Effect: settings.ApprovalEffectAsk}},
	})))
	device := settings.DefaultSessionLimits()
	device.MaxIterations++
	device.SpendWarningRatio = 0.3
	testutil.FailErr(t, "store device limits", deps.Settings.Limits.UpdateGlobal(testutil.SetTo(device)))

	h := &Handler{
		Deps:      Deps{Events: deps.Events, Projects: deps.Projects, Sessions: deps.Sessions, Service: deps.Settings, ReviewSkips: deps.ReviewSkips},
		responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)},
	}
	for _, tc := range []struct {
		file   string
		update http.HandlerFunc
		body   string
		own    map[string]int
	}{
		{settingsoverlay.BasenameReview, h.HandleUpdateReview, `{}`, nil},
		{settingsoverlay.BasenameReview, h.HandleUpdateReview, `{"review_paths":[{"path":"own/**"}]}`, map[string]int{"review_paths": 1}},
		{settingsoverlay.BasenameApprovals, h.HandleUpdateApprovals, `{}`, nil},
		{settingsoverlay.BasenameApprovals, h.HandleUpdateApprovals, `{"rules":[{"category":"command","pattern":"own *","effect":"ask"}]}`, map[string]int{"rules": 1}},
		{settingsoverlay.BasenameVerify, h.HandleUpdateVerify, `{"test":"make check"}`, map[string]int{"test": 0}},
		{settingsoverlay.BasenameLimits, h.HandleUpdateLimits, `{"spend_ceiling_enabled":true,"session_spend_ceiling_nano_usd":1000000000}`,
			map[string]int{"spend_ceiling_enabled": 0, "session_spend_ceiling_usd": 0}},
	} {
		t.Run(tc.file+" "+tc.body, func(t *testing.T) {
			dir := t.TempDir()
			proj, err := deps.Projects.Create(t.Context(), project.CreateParams{Name: "p", Roots: []project.AttachRootParams{{Path: dir}}})
			testutil.FailErr(t, "create project", err)
			req := httptest.NewRequest(http.MethodPatch, "/v1/settings/x?scope=project&project_id="+proj.ID, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			tc.update(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("save: status=%d body=%s", rec.Code, rec.Body.String())
			}
			stored := map[string]any{}
			data, err := os.ReadFile(filepath.Clean(settingsoverlay.ProjectOverlayPath(dir, tc.file)))
			if !os.IsNotExist(err) {
				testutil.FailErr(t, "read "+tc.file, err)
			}
			testutil.FailErr(t, "decode "+tc.file, yaml.Unmarshal(data, &stored))
			for key, value := range stored {
				count, own := tc.own[key]
				if v := reflect.ValueOf(value); own || !v.IsValid() || v.IsZero() || (v.Kind() == reflect.Slice && v.Len() == 0) {
					if rows, list := value.([]any); own && list && len(rows) != count {
						t.Errorf("%s holds %d rows, the project chose %d: %v", key, len(rows), count, rows)
					}
					continue
				}
				t.Errorf("the project stores %s = %v, which it only inherits", key, value)
			}
		})
	}
}
