package settings

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
)

func TestReviewStoreLayeredSnapshotAndRevisionReconciliation(t *testing.T) {
	dir := t.TempDir()
	globalPath := filepath.Join(dir, "global-review.yaml")
	store, err := NewReviewStoreAt(globalPath)
	if err != nil {
		t.Fatalf("NewReviewStoreAt: %v", err)
	}
	if err := store.PutGlobal(ReviewConfig{
		ReviewPaths: []ContentReviewRule{{Tool: "write", Path: "infra/**"}},
	}); err != nil {
		t.Fatalf("PutGlobal: %v", err)
	}
	proj := filepath.Join(dir, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	if err := store.PutProject(proj, ReviewConfig{
		ReviewPaths: []ContentReviewRule{{Tool: "write", Path: "src/a.ts"}},
	}); err != nil {
		t.Fatalf("PutProject: %v", err)
	}

	snap1, err := store.Snapshot(llm.SettingsScopeProject, proj)
	if err != nil {
		t.Fatalf("Snapshot 1: %v", err)
	}
	if len(snap1.Owned.ReviewPaths) != 1 || snap1.Owned.ReviewPaths[0].Path != "src/a.ts" {
		t.Fatalf("Owned = %+v, want [src/a.ts]", snap1.Owned.ReviewPaths)
	}
	if len(snap1.Inherited) == 0 || snap1.Inherited[len(snap1.Inherited)-1].Rule.Path != "infra/**" {
		t.Fatalf("Inherited = %+v, want global infra/**", snap1.Inherited)
	}
	if len(snap1.Effective.ReviewPaths) != len(snap1.Inherited)+1 {
		t.Fatalf("Effective len = %d, want inherited(%d)+1", len(snap1.Effective.ReviewPaths), len(snap1.Inherited))
	}
	if snap1.Revision == "" {
		t.Fatal("Revision must be non-empty")
	}

	// Repeated project-owned edits never copy global/bundled rules into project/review.yaml.
	for _, nextPaths := range [][]ContentReviewRule{
		{{Tool: "write", Path: "src/a.ts"}, {Tool: "write", Path: "src/b.ts"}},
		{{Tool: "write", Path: "src/a.ts"}, {Tool: "write", Path: "src/b.ts"}, {Tool: "write", Path: "src/c.ts"}},
	} {
		cur, err := store.Snapshot(llm.SettingsScopeProject, proj)
		if err != nil {
			t.Fatalf("Snapshot before edit: %v", err)
		}
		if _, err := store.PutScoped(llm.SettingsScopeProject, proj, ReviewConfig{ReviewPaths: nextPaths}, cur.Revision); err != nil {
			t.Fatalf("PutScoped: %v", err)
		}
	}
	rawProjectFile, err := os.ReadFile(projectReviewPath(proj))
	if err != nil {
		t.Fatalf("read project review.yaml: %v", err)
	}
	if strings.Contains(string(rawProjectFile), "infra/**") {
		t.Fatalf("project review.yaml copied inherited global rule:\n%s", rawProjectFile)
	}

	// Reconcile stale editor autosave against a concurrent PutScoped update.
	staleSnap, err := store.Snapshot(llm.SettingsScopeProject, proj)
	if err != nil {
		t.Fatalf("Snapshot stale: %v", err)
	}
	if _, err := store.PutScoped(
		llm.SettingsScopeProject,
		proj,
		ReviewConfig{ReviewPaths: []ContentReviewRule{{Tool: "write", Path: "src/concurrent.ts"}}},
		staleSnap.Revision,
	); err != nil {
		t.Fatalf("PutScoped concurrent: %v", err)
	}
	afterConcurrentBytes, err := os.ReadFile(projectReviewPath(proj))
	if err != nil {
		t.Fatalf("read after concurrent PutScoped: %v", err)
	}
	_, err = store.PutScoped(
		llm.SettingsScopeProject,
		proj,
		ReviewConfig{ReviewPaths: []ContentReviewRule{{Tool: "write", Path: "src/a.ts"}}},
		staleSnap.Revision,
	)
	if !errors.Is(err, ErrReviewRevisionConflict) {
		t.Fatalf("stale PutScoped err = %v, want ErrReviewRevisionConflict", err)
	}
	afterRejectedBytes, err := os.ReadFile(projectReviewPath(proj))
	if err != nil {
		t.Fatalf("read after rejected stale PutScoped: %v", err)
	}
	if string(afterRejectedBytes) != string(afterConcurrentBytes) {
		t.Fatalf("stale PutScoped overwrote concurrent update:\nbefore:\n%s\nafter:\n%s", afterConcurrentBytes, afterRejectedBytes)
	}
}

func TestReviewSettingsFollowDeviceChangesOutsideTheEditor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review.yaml")
	project := t.TempDir()
	store, err := NewReviewStoreAt(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	before, err := store.Snapshot(llm.SettingsScopeGlobal, "")
	if err != nil {
		t.Fatalf("read initial revision: %v", err)
	}
	if err := os.WriteFile(path, []byte("review_paths:\n  - path: external/**\n"), 0o600); err != nil {
		t.Fatalf("write external rules: %v", err)
	}
	snap, err := store.Snapshot(llm.SettingsScopeProject, project)
	if err != nil {
		t.Fatalf("read inherited revision: %v", err)
	}
	if !snap.Effective.MatchesReviewPath("write", project, "external/file") || !store.Get(llm.SettingsScopeProject, project).MatchesReviewPath("write", project, "external/file") {
		t.Fatal("edited device rule was not applied")
	}
	if _, err := store.PutScoped(llm.SettingsScopeGlobal, "", ReviewConfig{}, before.Revision); !errors.Is(err, ErrReviewRevisionConflict) {
		t.Fatalf("stale write returned %v", err)
	}
	if err := os.WriteFile(path, []byte("review_paths: ["), 0o600); err != nil {
		t.Fatalf("break external rules: %v", err)
	}
	if !store.Get(llm.SettingsScopeProject, project).MatchesReviewPath("write", project, "other/file") {
		t.Fatal("unreadable device rule allowed write")
	}
	if _, err := store.Snapshot(llm.SettingsScopeGlobal, ""); err == nil {
		t.Fatal("unreadable device rules appeared editable")
	}
}

// A change runs as another tool once its editor is retired, so a rule saved for
// that editor holds for every tool that changes content.
func TestReviewRuleForARetiredEditorCoversEveryContentChange(t *testing.T) {
	root := t.TempDir()
	cfg := ReviewConfig{ReviewPaths: []ContentReviewRule{
		{Tool: "code_rewrite", Path: "src/a.ts"},
		{Tool: "restore_version", Path: "src/b.ts"},
	}}
	if !cfg.MatchesReviewPath("write", root, "src/a.ts") {
		t.Fatal("a write passed the rule saved for a retired editor")
	}
	if cfg.MatchesReviewPath("write", root, "src/b.ts") {
		t.Fatal("a rule for a current tool held another tool")
	}
}
