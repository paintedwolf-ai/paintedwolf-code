package settings

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLimitsStoreReadsLiveProjectFileAfterSave(t *testing.T) {
	store, err := NewLimitsStoreAt(filepath.Join(t.TempDir(), "limits.yaml"))
	testutil.FailErr(t, "NewLimitsStoreAt", err)
	dir := t.TempDir()
	limitsPath := filepath.Join(dir, settingsoverlay.DirName(), settingsoverlay.BasenameLimits)

	testutil.FailErr(t, "PutProject initial", store.PutProject(dir, SessionLimits{SessionSpendCeilingUSD: 5}))
	if got := store.Get(llm.SettingsScopeProject, dir).SessionSpendCeilingUSD; got != 5 {
		t.Fatalf("after PutProject SessionSpendCeilingUSD = %v, want 5", got)
	}

	// Edit on disk: same store reflects updated limit.
	testutil.FailErr(t, "edit limits.yaml", os.WriteFile(limitsPath, []byte("session_spend_ceiling_usd: 12\n"), 0o600))
	if got := store.Get(llm.SettingsScopeProject, dir).SessionSpendCeilingUSD; got != 12 {
		t.Fatalf("after edit SessionSpendCeilingUSD = %v, want 12", got)
	}

	// Delete on disk: same store falls back to bundled/global default.
	testutil.FailErr(t, "delete limits.yaml", os.Remove(limitsPath))
	defaultBudget := store.Get(llm.SettingsScopeGlobal, "").SessionSpendCeilingUSD
	if got := store.Get(llm.SettingsScopeProject, dir).SessionSpendCeilingUSD; got != defaultBudget {
		t.Fatalf("after delete SessionSpendCeilingUSD = %v, want default %v", got, defaultBudget)
	}

	// Re-save, then break on disk: rejection reported and refused save leaves bytes alone.
	testutil.FailErr(t, "re-save PutProject", store.PutProject(dir, SessionLimits{SessionSpendCeilingUSD: 7}))
	const broken = "session_spend_ceiling_usd: [not-a-number\n"
	testutil.FailErr(t, "break limits.yaml", os.WriteFile(limitsPath, []byte(broken), 0o600))
	if rej := store.ProjectRejected(dir); len(rej) == 0 {
		t.Fatal("expected ProjectRejected after breaking limits.yaml")
	}
	if got := store.Get(llm.SettingsScopeProject, dir).SessionSpendCeilingUSD; got != defaultBudget {
		t.Fatalf("after break SessionSpendCeilingUSD = %v, want default %v", got, defaultBudget)
	}
	if err := store.PutProject(dir, SessionLimits{SessionSpendCeilingUSD: 9}); !errors.Is(err, ErrProjectSettingsNeedRepair) {
		t.Fatalf("PutProject on broken file err = %v, want ErrProjectSettingsNeedRepair", err)
	}
	raw, err := os.ReadFile(limitsPath)
	testutil.FailErr(t, "read broken limits.yaml", err)
	if string(raw) != broken {
		t.Fatalf("refused PutProject modified bytes: got %q, want %q", string(raw), broken)
	}
}

func TestReviewStoreReadsLiveProjectFileAfterSave(t *testing.T) {
	store, err := NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
	testutil.FailErr(t, "NewReviewStoreAt", err)
	dir := t.TempDir()
	reviewPath := filepath.Join(dir, settingsoverlay.DirName(), settingsoverlay.BasenameReview)

	testutil.FailErr(t, "PutProject initial", store.PutProject(dir, ReviewConfig{
		ReviewPaths: []ContentReviewRule{{Path: "docs/**"}},
	}))
	if !store.Get(llm.SettingsScopeProject, dir).MatchesReviewPath("edit", dir, "docs/a.md") {
		t.Fatal("expected docs/a.md to match saved review rule")
	}

	// Edit on disk: same store reflects updated rule and drops old one.
	testutil.FailErr(t, "edit review.yaml", os.WriteFile(reviewPath, []byte("review_paths:\n  - path: infra/**\n"), 0o600))
	cfg := store.Get(llm.SettingsScopeProject, dir)
	if !cfg.MatchesReviewPath("edit", dir, "infra/main.tf") || cfg.MatchesReviewPath("edit", dir, "docs/a.md") {
		t.Fatalf("after edit rules did not reload: %+v", cfg.ReviewPaths)
	}

	// Delete on disk: same store falls back to bundled/global config.
	testutil.FailErr(t, "delete review.yaml", os.Remove(reviewPath))
	if store.Get(llm.SettingsScopeProject, dir).MatchesReviewPath("edit", dir, "infra/main.tf") {
		t.Fatal("after delete infra/main.tf should no longer match")
	}

	// Re-save, then break on disk: rejection reported, fail-closed ** rule applies,
	// and refused save leaves bytes alone.
	testutil.FailErr(t, "re-save PutProject", store.PutProject(dir, ReviewConfig{
		ReviewPaths: []ContentReviewRule{{Path: "docs/**"}},
	}))
	const broken = "review_paths: [unterminated\n"
	testutil.FailErr(t, "break review.yaml", os.WriteFile(reviewPath, []byte(broken), 0o600))
	if rej := store.ProjectRejected(dir); len(rej) == 0 {
		t.Fatal("expected ProjectRejected after breaking review.yaml")
	}
	if !store.Get(llm.SettingsScopeProject, dir).MatchesReviewPath("edit", dir, "unrelated/file.go") {
		t.Fatal("expected fail-closed review-everything rule when review.yaml is broken")
	}
	if err := store.PutProject(dir, ReviewConfig{ReviewPaths: []ContentReviewRule{{Path: "src/**"}}}); !errors.Is(err, ErrProjectSettingsNeedRepair) {
		t.Fatalf("PutProject on broken file err = %v, want ErrProjectSettingsNeedRepair", err)
	}
	raw, err := os.ReadFile(reviewPath)
	testutil.FailErr(t, "read broken review.yaml", err)
	if string(raw) != broken {
		t.Fatalf("refused PutProject modified bytes: got %q, want %q", string(raw), broken)
	}
}
