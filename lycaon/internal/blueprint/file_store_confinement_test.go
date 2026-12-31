package blueprint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBlueprintConfinementRefusesEscapingSymlink(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	outsideDir := t.TempDir()
	sentinelPath := filepath.Join(outsideDir, "sentinel.md")
	sentinelBody := "---\ntitle: SECRET_SENTINEL_TITLE\nstatus: approved\n---\n\nSECRET_SENTINEL_BODY\n"
	testutil.FailErr(t, "write outside sentinel", os.WriteFile(sentinelPath, []byte(sentinelBody), 0o600))

	store := NewFileStoreForTest(projectDir)
	mgr := NewManager(store)
	ctx := context.Background()

	ordinary, err := mgr.Create(ctx, "p1", "Ordinary Plan", ConventionPath("ordinary.md"), "", "# Ordinary\n")
	testutil.FailErr(t, "create ordinary blueprint", err)

	nestedRel := ConventionPath("nested/subplan.md")
	nested, err := mgr.Create(ctx, "p1", "Nested Plan", nestedRel, "", "# Nested\n")
	testutil.FailErr(t, "create nested blueprint", err)

	escapeRel := ConventionPath("escape.md")
	escapeAbs := filepath.Join(projectDir, filepath.FromSlash(escapeRel))
	testutil.FailErr(t, "symlink outside sentinel", os.Symlink(sentinelPath, escapeAbs))

	summaries, truncated, err := mgr.List(ctx, "p1")
	testutil.FailErr(t, "manager List", err)
	if truncated {
		t.Fatalf("truncated = true, want false")
	}
	if len(summaries) != 2 {
		t.Fatalf("List returned %d entries (%+v), want 2", len(summaries), summaries)
	}
	foundByPath := map[string]api.BlueprintSummary{}
	for _, item := range summaries {
		if strings.Contains(item.Title, "SECRET_SENTINEL") || item.Path == escapeRel {
			t.Fatalf("escaping sentinel leaked into List: %+v", item)
		}
		foundByPath[item.Path] = item
	}
	if got := foundByPath[ordinary.Path]; got.ID != ordinary.ID || got.Title != "Ordinary Plan" {
		t.Fatalf("ordinary summary = %+v, want id=%s title=Ordinary Plan", got, ordinary.ID)
	}
	if got := foundByPath[nested.Path]; got.ID != nested.ID || got.Title != "Nested Plan" {
		t.Fatalf("nested summary = %+v, want id=%s title=Nested Plan", got, nested.ID)
	}

	if bp, getErr := mgr.Get(ctx, "p1", escapeRel); getErr == nil || bp != nil {
		t.Fatalf("Get(%q) = (%+v, %v), want confinement error", escapeRel, bp, getErr)
	} else if !errors.Is(getErr, fseffect.ErrSymlink) {
		t.Fatalf("Get(%q) error = %v, want fseffect.ErrSymlink", escapeRel, getErr)
	}

	if bp, updErr := store.UpdateContent(ctx, "p1", escapeRel, "# Overwrite\n", ContentDigest(sentinelBody)); updErr == nil || bp != nil {
		t.Fatalf("UpdateContent(%q) = (%+v, %v), want confinement error", escapeRel, bp, updErr)
	} else if !errors.Is(updErr, fseffect.ErrSymlink) {
		t.Fatalf("UpdateContent(%q) error = %v, want fseffect.ErrSymlink", escapeRel, updErr)
	}

	// Ordinary update succeeds cleanly.
	revised := "# Updated ordinary\n"
	updated, err := mgr.Update(ctx, "p1", ordinary.Path, &revised, nil)
	testutil.FailErr(t, "update ordinary blueprint", err)
	if !strings.Contains(updated.Content, "Updated ordinary") {
		t.Fatalf("updated content = %q", updated.Content)
	}

	gotSentinel, err := os.ReadFile(sentinelPath)
	testutil.FailErr(t, "read sentinel", err)
	if string(gotSentinel) != sentinelBody {
		t.Fatalf("outside sentinel modified: %q", gotSentinel)
	}
}

func TestBlueprintDeleteRefusesSwappedAncestorSymlink(t *testing.T) {
	t.Parallel()
	projectDir := t.TempDir()
	outsideDir := t.TempDir()
	sentinelPath := filepath.Join(outsideDir, "target.md")
	testutil.FailErr(t, "write outside sentinel", os.WriteFile(sentinelPath, []byte("keep-sentinel\n"), 0o600))

	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)
	store := NewFileStoreForTest(projectDir)
	mgr := NewManager(store)
	ctx := context.Background()

	rel := ConventionPath("sub/target.md")
	_, err := mgr.Create(ctx, testdbseed.DefaultProjectID, "Sub Target", rel, "", "# Sub\n")
	testutil.FailErr(t, "create nested blueprint", err)

	// Swap ancestor folder `.paintedwolf/blueprints/sub` for a symlink to outsideDir.
	subDir := filepath.Join(projectDir, filepath.FromSlash(BlueprintsDir()), "sub")
	testutil.FailErr(t, "remove original sub dir", os.RemoveAll(subDir))
	testutil.FailErr(t, "symlink ancestor to outside", os.Symlink(outsideDir, subDir))

	err = mgr.Delete(ctx, testdbseed.DefaultProjectID, rel)
	if !errors.Is(err, fseffect.ErrSymlink) {
		t.Fatalf("Delete through swapped ancestor error = %v, want fseffect.ErrSymlink", err)
	}

	gotSentinel, readErr := os.ReadFile(sentinelPath)
	testutil.FailErr(t, "read outside sentinel after delete", readErr)
	if string(gotSentinel) != "keep-sentinel\n" {
		t.Fatalf("outside sentinel changed: %q", gotSentinel)
	}

	// Missing blueprint still returns ErrNotFound.
	if err := mgr.Delete(ctx, testdbseed.DefaultProjectID, ConventionPath("does-not-exist.md")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete missing error = %v, want ErrNotFound", err)
	}

	// Leaf symlink is refused by Delete and leaves target intact.
	leafRel := ConventionPath("leaf-link.md")
	testutil.FailErr(t, "create leaf symlink", os.Symlink(sentinelPath, filepath.Join(projectDir, filepath.FromSlash(leafRel))))
	if err := mgr.Delete(ctx, testdbseed.DefaultProjectID, leafRel); err == nil {
		t.Fatal("Delete removed a leaf symlink; want refusal")
	}
	if _, statErr := os.Stat(sentinelPath); statErr != nil {
		t.Fatalf("sentinel missing after leaf symlink delete: %v", statErr)
	}
}

func TestUnreadableFolderHidesOnlyItsOwnBlueprints(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("folder permissions do not bind root")
	}
	projectDir := t.TempDir()
	mgr := NewManager(NewFileStoreForTest(projectDir))
	ctx := t.Context()
	locked, err := mgr.Create(ctx, "p1", "Locked", ConventionPath("a-locked/plan.md"), "", "# Locked\n")
	testutil.FailErr(t, "create blueprint in the folder to lock", err)
	lockedDir := filepath.Join(projectDir, filepath.FromSlash(BlueprintsDir()), "a-locked")
	t.Cleanup(func() { testutil.FailErr(t, "unlock folder", os.Chmod(lockedDir, 0o700)) })
	testutil.FailErr(t, "lock folder", os.Chmod(lockedDir, 0))

	// With nothing else to show, an empty list would claim there are no blueprints.
	if items, _, err := mgr.List(ctx, "p1"); !errors.Is(err, ErrFolderUnread) {
		t.Fatalf("List with only an unreadable folder = (%+v, %v), want ErrFolderUnread", items, err)
	}

	open, err := mgr.Create(ctx, "p1", "Open", ConventionPath("open.md"), "", "# Open\n")
	testutil.FailErr(t, "create readable blueprint", err)
	items, _, err := mgr.List(ctx, "p1")
	testutil.FailErr(t, "list beside an unreadable folder", err)
	if len(items) != 1 || items[0].Path != open.Path {
		t.Fatalf("List = %+v, want only %s", items, open.Path)
	}
	if got, err := mgr.PathForID(ctx, "p1", open.ID); err != nil || got != open.Path {
		t.Fatalf("PathForID(readable) = (%q, %v), want %q", got, err, open.Path)
	}
	if _, err := mgr.PathForID(ctx, "p1", locked.ID); !errors.Is(err, ErrFolderUnread) {
		t.Fatalf("PathForID(unreadable) error = %v, want ErrFolderUnread instead of not found", err)
	}
}
