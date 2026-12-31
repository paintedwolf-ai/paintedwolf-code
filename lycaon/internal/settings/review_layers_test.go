package settings

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	if len(snap1.Inherited.ReviewPaths) == 0 || snap1.Inherited.ReviewPaths[len(snap1.Inherited.ReviewPaths)-1].Path != "infra/**" {
		t.Fatalf("Inherited = %+v, want global infra/**", snap1.Inherited.ReviewPaths)
	}
	if len(snap1.Effective.ReviewPaths) != len(snap1.Inherited.ReviewPaths)+1 {
		t.Fatalf("Effective len = %d, want inherited(%d)+1", len(snap1.Effective.ReviewPaths), len(snap1.Inherited.ReviewPaths))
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

	// Reconcile stale editor autosave against concurrent SkipPath.
	staleSnap, err := store.Snapshot(llm.SettingsScopeProject, proj)
	if err != nil {
		t.Fatalf("Snapshot stale: %v", err)
	}
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	if err := store.SkipPath(llm.SettingsScopeProject, proj, "write", "src/a.ts", ReviewPathSkipModeDay, now); err != nil {
		t.Fatalf("SkipPath concurrent: %v", err)
	}
	afterSkipBytes, err := os.ReadFile(projectReviewPath(proj))
	if err != nil {
		t.Fatalf("read after skip: %v", err)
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
	if string(afterRejectedBytes) != string(afterSkipBytes) {
		t.Fatalf("stale PutScoped overwrote concurrent SkipPath:\nbefore:\n%s\nafter:\n%s", afterSkipBytes, afterRejectedBytes)
	}
}
