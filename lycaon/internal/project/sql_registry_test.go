package project

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
)

func TestReservedDraftOnlyReclaimsItsOwnEmptyDirectoryOnAbort(t *testing.T) {
	data := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", data)
	reg := NewSQLRegistry(testdbfixture.Open(t, "store.db"))
	abort := errors.New("reservation stopped")
	for _, tc := range []struct {
		name        string
		preexisting bool
		write       bool
	}{
		{name: "fresh"},
		{name: "existing empty", preexisting: true},
		{name: "content arrived", write: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.NewString()
			path := enginepaths.DraftWorkspaceUnder(data, id)
			if tc.preexisting {
				testutil.FailErr(t, "create retained scratch", os.MkdirAll(path, 0o700))
			}
			_, err := reg.CreateReserved(t.Context(), id, CreateParams{Draft: true}, func(context.Context, *sql.Tx) error {
				if tc.write {
					testutil.FailErr(t, "write scratch content", os.WriteFile(filepath.Join(path, "keep.txt"), []byte("keep"), 0o600))
				}
				return abort
			})
			if !errors.Is(err, abort) {
				t.Fatalf("create error = %v, want reservation cancellation", err)
			}
			_, statErr := os.Stat(path)
			if tc.preexisting || tc.write {
				testutil.FailErr(t, "retained scratch", statErr)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("fresh scratch after abort: %v, want absent", statErr)
			}
			if _, err := reg.Get(t.Context(), id); !errors.Is(err, ErrNotFound) {
				t.Fatalf("aborted project = %v, want absent", err)
			}
		})
	}
}

func TestSQLRegistryPersistence(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "store.db")

	sqlDB := testdbfixture.OpenPath(t, dbPath)
	reg := NewSQLRegistry(sqlDB)
	p1, err := createWithRoot(context.Background(), reg, dir)
	testutil.FailErr(t, "reg.Create failed", err)
	testutil.FailErr(t, "close database for reopen", sqlDB.Close())

	sqlDB2 := testdbfixture.OpenPath(t, dbPath)
	reg2 := NewSQLRegistry(sqlDB2)
	p2, err := reg2.Get(context.Background(), p1.ID)
	testutil.FailErr(t, "reg2.Get failed", err)
	if PrimaryRootPath(p2) != PrimaryRootPath(p1) {
		t.Fatalf("path = %q want %q", PrimaryRootPath(p2), PrimaryRootPath(p1))
	}
}

func TestSQLRegistryPatchAppliesMetadataSet(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	reg := NewSQLRegistry(sqlDB)
	draft, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	name := "Release work"
	starred := true
	patched, err := reg.Patch(ctx, draft.ID, PatchParams{
		Name:    &name,
		Starred: &starred,
	})
	testutil.FailErr(t, "patch project", err)
	if patched.Name != name || !patched.Starred || !patched.IsDraft {
		t.Fatalf("patched project = %#v", patched)
	}
}

func TestSQLRegistryTrustSeenPersists(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	sqlDB := testdbfixture.Open(t, "store.db")
	reg := NewSQLRegistry(sqlDB)
	p, err := createWithRoot(t.Context(), reg, t.TempDir())
	testutil.FailErr(t, "CreateWithRoot", err)

	_, err = reg.MarkTrustSeen(t.Context(), p.ID, p, map[string]SeenRecord{
		"project_mcp": {Stamp: "stamp-1"},
	})
	testutil.FailErr(t, "MarkTrustSeen", err)

	got, err := reg.Get(t.Context(), p.ID)
	testutil.FailErr(t, "Get", err)
	if !SurfaceSeen(*got, "project_mcp", "stamp-1") {
		t.Fatalf("seen record did not survive the round trip: %+v", got.TrustSeen)
	}
}

// Seen records preserve the reported state across root changes.
func TestSQLRegistryTrustSeenSurvivesRootChange(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	sqlDB := testdbfixture.Open(t, "store.db")
	reg := NewSQLRegistry(sqlDB)
	p, err := createWithRoot(t.Context(), reg, t.TempDir())
	testutil.FailErr(t, "CreateWithRoot", err)
	_, err = reg.MarkTrustSeen(t.Context(), p.ID, p, map[string]SeenRecord{"skills": {Stamp: "s"}})
	testutil.FailErr(t, "MarkTrustSeen", err)

	_, err = reg.AttachRoot(t.Context(), p.ID, AttachRootParams{Path: t.TempDir()})
	testutil.FailErr(t, "AttachRoot", err)

	got, err := reg.Get(t.Context(), p.ID)
	testutil.FailErr(t, "Get", err)
	if !SurfaceSeen(*got, "skills", "s") {
		t.Fatalf("attaching a root discarded the seen record: %+v", got.TrustSeen)
	}
}

func TestSQLRegistryTrustEnabledPersists(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	sqlDB := testdbfixture.Open(t, "store.db")
	reg := NewSQLRegistry(sqlDB)
	p, err := createWithRoot(t.Context(), reg, t.TempDir())
	testutil.FailErr(t, "CreateWithRoot", err)

	_, err = reg.SetTrustEnabled(t.Context(), p.ID, map[string]bool{"scan_config": false})
	testutil.FailErr(t, "SetTrustEnabled", err)

	got, err := reg.Get(t.Context(), p.ID)
	testutil.FailErr(t, "Get", err)
	if TrustEnabled(*got, "scan_config") {
		t.Fatalf("trust_enabled did not persist: %+v", got.TrustEnabled)
	}
}

func TestSQLTrustBaselineBytesStayOutOfProjectRows(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	database := testdbfixture.Open(t, "store.db")
	registry := NewSQLRegistry(database)
	p, err := createWithRoot(t.Context(), registry, t.TempDir())
	testutil.FailErr(t, "create project", err)
	record := SeenRecord{Stamp: "first", ReadAt: "2026-09-15T12:00:00Z", Files: []TrustReadFile{{RootID: p.Roots[0].ID, RootLabel: "Root", Path: "AGENTS.md", Content: "retained text", SHA256: "hash"}}, BeforeFiles: []TrustReadFile{{RootID: p.Roots[0].ID, Path: "AGENTS.md", Content: "previous text", SHA256: "previous"}}}
	updated, err := registry.MarkTrustSeen(t.Context(), p.ID, p, map[string]SeenRecord{"agents_md": record})
	testutil.FailErr(t, "capture baseline", err)
	if len(updated.TrustSeen["agents_md"].Files) != 0 || len(updated.TrustSeen["agents_md"].BeforeFiles) != 0 {
		t.Fatal("ordinary project response loaded configuration bodies")
	}
	reopened := NewSQLRegistry(database)
	baseline, err := reopened.ReadTrustBaseline(t.Context(), p.ID)
	testutil.FailErr(t, "read retained baseline", err)
	if len(baseline["agents_md"].Files) != 1 || baseline["agents_md"].Files[0].Content != "retained text" || len(baseline["agents_md"].BeforeFiles) != 1 || baseline["agents_md"].BeforeFiles[0].Content != "previous text" {
		t.Fatalf("retained baseline = %+v", baseline)
	}
	_, err = registry.MarkTrustSeen(t.Context(), p.ID, p, map[string]SeenRecord{"agents_md": {Stamp: "stale"}})
	if !errors.Is(err, ErrTrustReviewChanged) {
		t.Fatalf("stale capture = %v", err)
	}
	after, err := reopened.ReadTrustBaseline(t.Context(), p.ID)
	testutil.FailErr(t, "read baseline after conflict", err)
	if after["agents_md"].Files[0].Content != "retained text" {
		t.Fatal("conflict replaced retained bytes")
	}
}

func TestRegistriesAllowAnyExistingDirectoryAndPreserveStructuralChecks(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "paintedwolf")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)

	cfgRoot, err := configdir.Root()
	testutil.FailErr(t, "resolve configdir root", err)

	dirs := []string{
		home,
		filepath.Join(home, ".config"),
		filepath.Join(home, ".ssh"),
		filepath.Join(home, "Library", "Keychains"),
		cfgRoot,
		filepath.Join(home, "ordinary-project"),
	}
	for _, dir := range dirs {
		testutil.FailErr(t, "mkdir fixture", os.MkdirAll(dir, 0o700))
	}

	ctx := t.Context()
	reg := newProjectRegistry(t)

	p, err := createWithRoot(ctx, reg, home)
	if err != nil {
		t.Fatalf("createWithRoot($HOME): %v", err)
	}
	for _, extra := range dirs[1:] {
		if _, err := reg.AttachRoot(ctx, p.ID, AttachRootParams{Path: extra}); err != nil {
			t.Fatalf("AttachRoot(%q): %v", extra, err)
		}
	}

	// Read-only registration check for filesystem root ("/").
	if _, err := reg.AttachRoot(ctx, p.ID, AttachRootParams{Path: string(filepath.Separator), Label: "fs-root"}); err != nil {
		t.Fatalf("AttachRoot(filesystem root): %v", err)
	}

	// Duplicate root is still rejected.
	if _, err := reg.AttachRoot(ctx, p.ID, AttachRootParams{Path: home}); !errors.Is(err, ErrDuplicateRoot) {
		t.Fatalf("duplicate AttachRoot($HOME) err = %v, want ErrDuplicateRoot", err)
	}

	// Empty, missing, and file paths are still rejected.
	if _, err := createWithRoot(ctx, reg, ""); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("empty CreateWithRoot err = %v, want ErrInvalidPath", err)
	}
	if _, err := createWithRoot(ctx, reg, filepath.Join(home, "missing")); !errors.Is(err, ErrPathNotFound) {
		t.Fatalf("missing CreateWithRoot err = %v, want ErrPathNotFound", err)
	}
	filePath := filepath.Join(home, "regular-file.txt")
	testutil.FailErr(t, "write file", os.WriteFile(filePath, []byte("hello"), 0o600))
	if _, err := createWithRoot(ctx, reg, filePath); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("file CreateWithRoot err = %v, want ErrNotDirectory", err)
	}
}

// List orders by last open, newest first, with creation order breaking ties
// between projects opened within one clock tick.
func TestSQLRegistryListRecentFirstAndReadModel(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "projects-list.db")
	reg := NewSQLRegistry(sqlDB)
	older, err := reg.Create(ctx, CreateParams{})
	testutil.FailErr(t, "create older", err)
	newer, err := reg.Create(ctx, CreateParams{})
	testutil.FailErr(t, "create newer", err)
	name := "named"
	_, err = reg.Patch(ctx, newer.ID, PatchParams{Name: &name})
	testutil.FailErr(t, "rename newer", err)

	listed := func() []Project {
		t.Helper()
		list, err := reg.List(ctx)
		testutil.FailErr(t, "list projects", err)
		return slices.DeleteFunc(list, func(p Project) bool { return p.ID != older.ID && p.ID != newer.ID })
	}
	got := listed()
	if len(got) != 2 || got[0].ID != newer.ID || got[1].ID != older.ID {
		t.Fatalf("listed = %+v, want newer %s then older %s", got, newer.ID, older.ID)
	}
	if got[0].Name != name || got[0].SessionCount != 0 || got[1].SessionCount != 0 {
		t.Fatalf("read model = %+v", got)
	}

	reopened := timelayout.Format(time.Now().UTC().Add(time.Hour))
	_, err = sqlDB.ExecContext(ctx, `UPDATE projects SET last_opened_at = ? WHERE id = ?`, reopened, older.ID)
	testutil.FailErr(t, "reopen older", err)
	if got := listed(); len(got) != 2 || got[0].ID != older.ID {
		t.Fatalf("listed after reopening older = %+v, want %s first", got, older.ID)
	}
}
