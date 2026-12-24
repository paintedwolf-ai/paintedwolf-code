package settings

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func writeProjectFile(t *testing.T, projectDir, basename, body string) string {
	t.Helper()
	path := settingsoverlay.ProjectOverlayPath(projectDir, basename)
	testutil.FailErr(t, "create overlay", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write "+basename, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func requireRefused(t *testing.T, rejected []ProjectRejection, basename, path, before string, put func() error) {
	t.Helper()
	if len(rejected) != 1 || !strings.Contains(rejected[0].Detail, settingsoverlay.Rel(basename)) {
		t.Fatalf("%s rejections = %+v, want one naming the file", basename, rejected)
	}
	if err := put(); !errors.Is(err, ErrProjectSettingsNeedRepair) {
		t.Fatalf("%s save over an unreadable file: err = %v", basename, err)
	}
	if got, _ := os.ReadFile(path); string(got) != before {
		t.Fatalf("%s was overwritten:\n%s", basename, got)
	}
}

func projectLimitsView(t *testing.T, store *LimitsStore, projectDir string) LimitsView {
	t.Helper()
	view, err := store.View(llm.SettingsScopeProject, projectDir)
	testutil.FailErr(t, "read project limits", err)
	return view
}

func TestAnUnreadableProjectLimitsFileIsReportedAndNothingStandsInForIt(t *testing.T) {
	store, err := NewLimitsStoreAt(filepath.Join(t.TempDir(), "limits.yaml"))
	testutil.FailErr(t, "NewLimitsStoreAt", err)
	for name, body := range map[string]string{
		"malformed":      "max_iterations: [\n",
		"misspelled key": "max_iteration: 7\n",
	} {
		t.Run(name, func(t *testing.T) {
			projectDir := t.TempDir()
			path := writeProjectFile(t, projectDir, settingsoverlay.BasenameLimits, body)
			if got, err := store.Get(llm.SettingsScopeProject, projectDir); err == nil {
				t.Fatalf("limits in force = %+v while the project's own are unknown", got)
			}
			requireRefused(t, projectLimitsView(t, store, projectDir).Rejected, settingsoverlay.BasenameLimits, path, body, func() error {
				return store.UpdateProject(projectDir, testutil.SetTo(SessionLimits{MaxIterations: 9}))
			})
		})
	}
	projectDir := t.TempDir()
	writeProjectFile(t, projectDir, settingsoverlay.BasenameLimits, "spend_ceiling_enabled: true\nsession_spend_ceiling_usd: 2\n")
	if got := projectLimitsView(t, store, projectDir); armedCeilingNano(got.Limits) != 2_000_000_000 || len(got.Rejected) != 0 {
		t.Fatalf("a valid file was not applied: %+v", got)
	}
	empty := t.TempDir()
	writeProjectFile(t, empty, settingsoverlay.BasenameLimits, "")
	if len(projectLimitsView(t, store, empty).Rejected) != 0 || len(projectLimitsView(t, store, t.TempDir()).Rejected) != 0 {
		t.Fatal("an empty or missing file was refused")
	}
}

// A limits.yaml written for a release that applied every key still loads: its
// spend guardrail applies, and the device-only keys are ignored and reported.
func TestProjectLimitsFileAppliesOnlyItsSpendGuardrail(t *testing.T) {
	store, err := NewLimitsStoreAt(filepath.Join(t.TempDir(), "limits.yaml"))
	testutil.FailErr(t, "NewLimitsStoreAt", err)
	device, err := store.Get(llm.SettingsScopeGlobal, "")
	testutil.FailErr(t, "read device limits", err)
	projectDir := t.TempDir()
	body := "max_iterations: 7\nmax_tool_result_bytes: 4096\ncoordinator_loop: false\nllm_turn_timeout_sec: 30\n" +
		"spend_ceiling_enabled: true\nsession_spend_ceiling_usd: 2\nspend_warning_ratio: 0.5\nspend_soft_stop: false\n"
	path := writeProjectFile(t, projectDir, settingsoverlay.BasenameLimits, body)

	view := projectLimitsView(t, store, projectDir)
	got := view.Limits
	if armedCeilingNano(got) != 2_000_000_000 || got.SpendWarningRatio != 0.5 || got.SpendSoftStopEnabled() {
		t.Fatalf("project spend guardrail not applied: %+v", got)
	}
	got.SessionSpendCeilingUSD, got.SpendCeilingEnabled, got.SpendWarningRatio, got.SpendSoftStop =
		device.SessionSpendCeilingUSD, device.SpendCeilingEnabled, device.SpendWarningRatio, device.SpendSoftStop
	if !reflect.DeepEqual(got, device) {
		t.Fatalf("device-only keys applied: got %+v, want the device's %+v", got, device)
	}
	if adapter, err := (ProjectLimitsAdapter{Store: store}).SessionLimits(projectDir); err != nil || armedCeilingNano(adapter) != 2_000_000_000 || adapter.MaxIterations != device.MaxIterations {
		t.Fatalf("session dispatch limits = %+v", adapter)
	}

	rejected := view.Rejected
	if len(rejected) != 1 || rejected[0].Code != wire.ProjectSettingsRejectProjectFieldsForbidden ||
		!strings.Contains(rejected[0].Detail, "coordinator_loop, llm_turn_timeout_sec, max_iterations, max_tool_result_bytes") {
		t.Fatalf("rejections = %+v, want the ignored device-only keys", rejected)
	}
	if rows := RejectedRows(rejected); len(rows) != 1 || rows[0].Code != wire.ProjectSettingsRejectProjectFieldsForbidden {
		t.Fatalf("rejected rows = %+v", rows)
	}
	requireRefused(t, rejected, settingsoverlay.BasenameLimits, path, body, func() error {
		return store.UpdateProject(projectDir, testutil.SetTo(SessionLimits{SpendCeilingEnabled: true, SessionSpendCeilingUSD: 1}))
	})
}

func TestProjectVerifyReportsAnUnreadableFileAndItsCommandAsUnknown(t *testing.T) {
	dir := t.TempDir()
	store, err := NewVerifyStoreAt(filepath.Join(dir, "verify.yaml"), filepath.Join(dir, "detect.json"))
	testutil.FailErr(t, "NewVerifyStoreAt", err)
	projectDir := t.TempDir()
	body := "tests: go test ./...\n"
	path := writeProjectFile(t, projectDir, settingsoverlay.BasenameVerify, body)
	if got, err := store.VerifyTestCommand(projectDir); err == nil {
		t.Fatalf("test command = %q while the project's declaration is unknown", got)
	}
	_, rejected, err := store.View(llm.SettingsScopeProject, projectDir)
	testutil.FailErr(t, "read project verify settings", err)
	requireRefused(t, rejected, settingsoverlay.BasenameVerify, path, body, func() error {
		return store.UpdateProject(projectDir, testutil.SetTo(VerifyConfig{Test: "make test"}))
	})
	if dto := VerifyToDTO("project", projectDir, VerifyConfig{}, VerifyDetectCandidate{Command: "go test ./..."}, true, rejected); dto.SuggestionState != "" || dto.DetectedCommand != "" || len(dto.Rejected) != 1 {
		t.Fatalf("a suggestion was offered over a file that must be fixed first: %+v", dto)
	}
}

func TestProjectReviewFailsClosedWhileItsFileIsUnreadable(t *testing.T) {
	store, err := NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
	testutil.FailErr(t, "NewReviewStoreAt", err)
	projectDir := t.TempDir()
	body := "review_paths:\n  - path: secrets/**\n    reson: typo\n"
	path := writeProjectFile(t, projectDir, settingsoverlay.BasenameReview, body)
	cfg := store.Get(llm.SettingsScopeProject, projectDir)
	if !cfg.MatchesReviewPath("write", "src/any/file.go") {
		t.Fatalf("an edit did not ask for review while review.yaml was unreadable: %+v", cfg.ReviewPaths)
	}
	layers := store.Layers(llm.SettingsScopeProject, projectDir)
	requireRefused(t, layers.Rejected, settingsoverlay.BasenameReview, path, body, func() error {
		return store.UpdateProject(projectDir, testutil.SetTo(ReviewConfig{}))
	})
	if got := ReviewToDTO("project", layers, "", nil); len(got.Rejected) != 1 || got.Rejected[0].Code != wire.ProjectSettingsRejectProjectUnreadable {
		t.Fatalf("review response rejected = %+v", got.Rejected)
	}
	healthy := t.TempDir()
	writeProjectFile(t, healthy, settingsoverlay.BasenameReview, "review_paths:\n  - path: secrets/**\n")
	if got := store.Get(llm.SettingsScopeProject, healthy); got.MatchesReviewPath("write", "src/any/file.go") || !got.MatchesReviewPath("write", "secrets/key.pem") {
		t.Fatalf("a readable review.yaml did not apply as written: %+v", got.ReviewPaths)
	}
}
