package settings

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/projectroot"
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

// projectStore is what each of the three project settings stores shares.
type projectStore interface {
	ProjectRejected(projectDir string) []ProjectRejection
}

func requireRefused(t *testing.T, store projectStore, projectDir, basename, path, before string, put func() error) {
	t.Helper()
	rejected := store.ProjectRejected(projectDir)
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

func TestProjectLimitsReportAnUnreadableFileAndKeepTheDevicesLimits(t *testing.T) {
	store, err := NewLimitsStoreAt(filepath.Join(t.TempDir(), "limits.yaml"))
	testutil.FailErr(t, "NewLimitsStoreAt", err)
	device := store.Get(llm.SettingsScopeGlobal, "")
	for name, body := range map[string]string{
		"malformed":      "max_iterations: [\n",
		"misspelled key": "max_iteration: 7\n",
	} {
		t.Run(name, func(t *testing.T) {
			projectDir := t.TempDir()
			path := writeProjectFile(t, projectDir, settingsoverlay.BasenameLimits, body)
			if got := store.Get(llm.SettingsScopeProject, projectDir); got != device {
				t.Fatalf("limits = %+v, want the device's %+v", got, device)
			}
			requireRefused(t, store, projectDir, settingsoverlay.BasenameLimits, path, body, func() error {
				return store.PutProject(projectDir, SessionLimits{MaxIterations: 9})
			})
		})
	}
	projectDir := t.TempDir()
	writeProjectFile(t, projectDir, settingsoverlay.BasenameLimits, "spend_ceiling_enabled: true\nsession_spend_ceiling_usd: 2\n")
	if got := store.Get(llm.SettingsScopeProject, projectDir); armedCeilingNano(got) != 2_000_000_000 || len(store.ProjectRejected(projectDir)) != 0 {
		t.Fatalf("a valid file was not applied: %+v", got)
	}
	empty := t.TempDir()
	writeProjectFile(t, empty, settingsoverlay.BasenameLimits, "")
	if len(store.ProjectRejected(empty)) != 0 || len(store.ProjectRejected(t.TempDir())) != 0 {
		t.Fatal("an empty or missing file was refused")
	}
}

// A limits.yaml written for a release that applied every key still loads: its
// spend guardrail applies, and the device-only keys are ignored and reported.
func TestProjectLimitsFileAppliesOnlyItsSpendGuardrail(t *testing.T) {
	store, err := NewLimitsStoreAt(filepath.Join(t.TempDir(), "limits.yaml"))
	testutil.FailErr(t, "NewLimitsStoreAt", err)
	device := store.Get(llm.SettingsScopeGlobal, "")
	projectDir := t.TempDir()
	body := "max_iterations: 7\nmax_tool_result_bytes: 4096\ncoordinator_loop: false\nllm_turn_timeout_sec: 30\n" +
		"spend_ceiling_enabled: true\nsession_spend_ceiling_usd: 2\nspend_warning_ratio: 0.5\nspend_soft_stop: false\n"
	path := writeProjectFile(t, projectDir, settingsoverlay.BasenameLimits, body)

	got := store.Get(llm.SettingsScopeProject, projectDir)
	if armedCeilingNano(got) != 2_000_000_000 || got.SpendWarningRatio != 0.5 || got.SpendSoftStopEnabled() {
		t.Fatalf("project spend guardrail not applied: %+v", got)
	}
	got.SessionSpendCeilingUSD, got.SpendCeilingEnabled, got.SpendWarningRatio, got.SpendSoftStop =
		device.SessionSpendCeilingUSD, device.SpendCeilingEnabled, device.SpendWarningRatio, device.SpendSoftStop
	if !reflect.DeepEqual(got, device) {
		t.Fatalf("device-only keys applied: got %+v, want the device's %+v", got, device)
	}
	if adapter := (ProjectLimitsAdapter{Store: store}).SessionLimits(projectDir); armedCeilingNano(adapter) != 2_000_000_000 || adapter.MaxIterations != device.MaxIterations {
		t.Fatalf("session dispatch limits = %+v", adapter)
	}

	rejected := store.ProjectRejected(projectDir)
	if len(rejected) != 1 || rejected[0].Code != wire.ProjectSettingsRejectProjectFieldsForbidden ||
		!strings.Contains(rejected[0].Detail, "coordinator_loop, llm_turn_timeout_sec, max_iterations, max_tool_result_bytes") {
		t.Fatalf("rejections = %+v, want the ignored device-only keys", rejected)
	}
	if rows := RejectedRows(rejected); len(rows) != 1 || rows[0].Code != wire.ProjectSettingsRejectProjectFieldsForbidden {
		t.Fatalf("rejected rows = %+v", rows)
	}
	requireRefused(t, store, projectDir, settingsoverlay.BasenameLimits, path, body, func() error {
		return store.PutProject(projectDir, SessionLimits{SpendCeilingEnabled: true, SessionSpendCeilingUSD: 1})
	})
}

func TestProjectVerifyReportsAnUnreadableFileAndDeclaresNoCommand(t *testing.T) {
	dir := t.TempDir()
	store, err := NewVerifyStoreAt(filepath.Join(dir, "verify.yaml"), filepath.Join(dir, "detect.json"))
	testutil.FailErr(t, "NewVerifyStoreAt", err)
	projectDir := t.TempDir()
	body := "tests: go test ./...\n"
	path := writeProjectFile(t, projectDir, settingsoverlay.BasenameVerify, body)
	if got := store.Get(llm.SettingsScopeProject, projectDir).Test; got != "" {
		t.Fatalf("test command = %q from a refused file", got)
	}
	requireRefused(t, store, projectDir, settingsoverlay.BasenameVerify, path, body, func() error {
		return store.PutProject(projectDir, VerifyConfig{Test: "make test"})
	})
	if dto := VerifyToDTO("project", projectDir, VerifyConfig{}, VerifyDetectCandidate{Command: "go test ./..."}, true, store.ProjectRejected(projectDir)); dto.SuggestionState != "" || dto.DetectedCommand != "" || len(dto.Rejected) != 1 {
		t.Fatalf("a suggestion was offered over a file that must be fixed first: %+v", dto)
	}
}

func TestProjectReviewFailsClosedWhileItsFileIsUnreadable(t *testing.T) {
	store, err := NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
	testutil.FailErr(t, "NewReviewStoreAt", err)
	projectDir := t.TempDir()
	body := "review_paths:\n  - path: secrets/**\n    reson: typo\n"
	path := writeProjectFile(t, projectDir, settingsoverlay.BasenameReview, body)
	folder := projectroot.RootRef{ID: "root", Path: projectDir, IsPrimary: true}
	place := projectroot.Place{Root: folder, Rel: "src/any/file.go", Abs: filepath.ToSlash(filepath.Join(projectDir, "src/any/file.go"))}
	unread, ok := store.RulesFor([]projectroot.RootRef{folder}).Unread([]projectroot.Place{place})
	if !ok || !strings.Contains(unread.Detail, settingsoverlay.BasenameReview) || !strings.Contains(unread.Detail, "reson") {
		t.Fatalf("a file under an unreadable review.yaml = %+v, %v; want the file and its fault", unread, ok)
	}
	requireRefused(t, store, projectDir, settingsoverlay.BasenameReview, path, body, func() error {
		return store.PutProject(projectDir, ReviewConfig{})
	})
	if got := ReviewToDTO("project", store.Layers(llm.SettingsScopeProject, projectDir), nil, store.ProjectRejected(projectDir), nil); len(got.Rejected) != 1 || got.Rejected[0].Code != wire.ProjectSettingsRejectProjectUnreadable {
		t.Fatalf("review response rejected = %+v", got.Rejected)
	}
	healthy := t.TempDir()
	writeProjectFile(t, healthy, settingsoverlay.BasenameReview, "review_paths:\n  - path: secrets/**\n")
	for path, want := range map[string]bool{"src/any/file.go": false, "secrets/key.pem": true} {
		if got := asksInFolder(store, healthy, path); got != want {
			t.Fatalf("%s under a readable review.yaml asks = %v, want %v", path, got, want)
		}
	}
}
