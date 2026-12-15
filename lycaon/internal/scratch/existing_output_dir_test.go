package scratch

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

type stubNames struct {
	bySession map[string]string
	byName    map[string]string
	err       error
}

func (s stubNames) NameFor(_ context.Context, sessionID string) (string, bool, error) {
	if s.err != nil {
		return "", false, s.err
	}
	name, ok := s.bySession[sessionID]
	return name, ok, nil
}

func (s stubNames) SessionFor(_ context.Context, name string) (string, bool, error) {
	if s.err != nil {
		return "", false, s.err
	}
	id, ok := s.byName[name]
	return id, ok, nil
}

func TestExistingOutputDirNonCreatingAndFailClosed(t *testing.T) {
	t.Run("missing_name_provider_fails_closed", func(t *testing.T) {
		f := New(t.TempDir())
		_, _, err := f.ExistingOutputDir(t.Context(), "sess-1")
		if !errors.Is(err, ErrNameUnavailable) {
			t.Fatalf("err = %v, want ErrNameUnavailable", err)
		}
	})

	t.Run("unassigned_session_returns_absent_without_creating_dirs", func(t *testing.T) {
		stateRoot := t.TempDir()
		f := New(stateRoot)
		f.BindNames(stubNames{bySession: map[string]string{}, byName: map[string]string{}})

		dir, ok, err := f.ExistingOutputDir(t.Context(), "sess-unassigned")
		if err != nil || ok || dir != "" {
			t.Fatalf("ExistingOutputDir = (%q, %t, %v), want (\"\", false, nil)", dir, ok, err)
		}
		for _, parent := range workAreaParents {
			if _, statErr := os.Lstat(filepath.Join(stateRoot, parent)); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatalf("parent %q unexpectedly exists after non-creating lookup: %v", parent, statErr)
			}
		}
	})

	t.Run("name_lookup_error_fails_closed", func(t *testing.T) {
		boom := errors.New("db unavailable")
		f := New(t.TempDir())
		f.BindNames(stubNames{err: boom})

		_, _, err := f.ExistingOutputDir(t.Context(), "sess-1")
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
	})

	t.Run("pending_migration_fails_closed", func(t *testing.T) {
		stateRoot := t.TempDir()
		legacyDir := filepath.Join(stateRoot, enginepaths.ScratchDirName, "sess-legacy")
		if err := os.MkdirAll(legacyDir, 0700); err != nil {
			t.Fatalf("mkdir legacy: %v", err)
		}
		f := New(stateRoot)
		f.BindNames(stubNames{
			bySession: map[string]string{"sess-legacy": "work-area-new"},
			byName:    map[string]string{"work-area-new": "sess-legacy"},
		})

		_, _, err := f.ExistingOutputDir(t.Context(), "sess-legacy")
		if !errors.Is(err, ErrMigrationPending) {
			t.Fatalf("err = %v, want ErrMigrationPending", err)
		}
	})

	t.Run("reclaimed_scratch_and_absent_output_stay_absent", func(t *testing.T) {
		stateRoot := t.TempDir()
		f := New(stateRoot)
		f.BindNames(stubNames{
			bySession: map[string]string{"sess-reclaimed": "work-reclaimed"},
			byName:    map[string]string{"work-reclaimed": "sess-reclaimed"},
		})

		dir, ok, err := f.ExistingOutputDir(t.Context(), "sess-reclaimed")
		if err != nil || ok || dir != "" {
			t.Fatalf("ExistingOutputDir = (%q, %t, %v), want (\"\", false, nil)", dir, ok, err)
		}
		if _, statErr := os.Lstat(filepath.Join(stateRoot, enginepaths.ScratchDirName, "work-reclaimed")); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("reclaimed scratch unexpectedly recreated: %v", statErr)
		}
		if _, statErr := os.Lstat(filepath.Join(stateRoot, enginepaths.SessionOutputDirName, "work-reclaimed")); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("absent output unexpectedly created: %v", statErr)
		}
	})

	t.Run("existing_output_returned_without_recreating_reclaimed_scratch", func(t *testing.T) {
		stateRoot := t.TempDir()
		f := New(stateRoot)
		f.BindNames(stubNames{
			bySession: map[string]string{"sess-live": "work-live"},
			byName:    map[string]string{"work-live": "sess-live"},
		})
		outDir := filepath.Join(stateRoot, enginepaths.SessionOutputDirName, "work-live")
		if err := os.MkdirAll(outDir, 0700); err != nil {
			t.Fatalf("mkdir output: %v", err)
		}

		dir, ok, err := f.ExistingOutputDir(t.Context(), "sess-live")
		if err != nil || !ok || dir == "" {
			t.Fatalf("ExistingOutputDir = (%q, %t, %v), want existing dir", dir, ok, err)
		}
		if _, statErr := os.Lstat(filepath.Join(stateRoot, enginepaths.ScratchDirName, "work-live")); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("reclaimed scratch unexpectedly recreated: %v", statErr)
		}
	})

	t.Run("non_directory_output_path_fails_closed", func(t *testing.T) {
		stateRoot := t.TempDir()
		f := New(stateRoot)
		f.BindNames(stubNames{
			bySession: map[string]string{"sess-file": "work-file"},
			byName:    map[string]string{"work-file": "sess-file"},
		})
		outParent := filepath.Join(stateRoot, enginepaths.SessionOutputDirName)
		if err := os.MkdirAll(outParent, 0700); err != nil {
			t.Fatalf("mkdir output parent: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outParent, "work-file"), []byte("not-a-dir"), 0600); err != nil {
			t.Fatalf("write file: %v", err)
		}

		_, _, err := f.ExistingOutputDir(t.Context(), "sess-file")
		if err == nil {
			t.Fatal("expected non-directory output path to fail closed")
		}
	})
}

func TestExistingScratchExportDirsRecoveryRequiresOwnedPair(t *testing.T) {
	const session, name = "session-id", "work-area"
	f := New(t.TempDir())
	dirs, err := f.Ensure(name)
	testutil.FailErr(t, "f.Ensure failed", err)
	names := stubNames{bySession: map[string]string{session: name}, byName: map[string]string{name: session}}
	f.BindNames(names)
	scratch, meta, ok, err := f.ExistingScratchExportDirs(t.Context(), session)
	if err != nil || !ok || scratch != dirs.Scratch || meta != dirs.ExportMeta || scratch == meta {
		t.Fatalf("recovery returned %q, %q, %t, %v for %+v", scratch, meta, ok, err, dirs)
	}
	checkDenied := func(ctx context.Context, target error) {
		t.Helper()
		s, m, exists, err := f.ExistingScratchExportDirs(ctx, session)
		if s != "" || m != "" || exists || err == nil || (target != nil && !errors.Is(err, target)) {
			t.Fatalf("unexpected recovery after authority loss: %q %q %t %v", s, m, exists, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	checkDenied(ctx, context.Canceled)
	names.byName[name] = "other"
	checkDenied(t.Context(), nil)
	names.byName[name] = session
	if _, err := f.Ensure(session); err != nil {
		testutil.FailErr(t, "f.Ensure failed", err)
	}
	checkDenied(t.Context(), ErrMigrationPending)
	f.BindNames(nil)
	checkDenied(t.Context(), ErrNameUnavailable)
}

func TestExistingScratchExportDirsNeverRecreatesOrFollowsReplacements(t *testing.T) {
	for _, part := range []string{"scratch", "export-meta"} {
		t.Run(part, func(t *testing.T) {
			f := New(t.TempDir())
			f.BindNames(stubNames{bySession: map[string]string{"s": "work"}, byName: map[string]string{"work": "s"}})
			dirs, err := f.Ensure("work")
			testutil.FailErr(t, "f.Ensure failed", err)
			path := dirs.Scratch
			if part == "export-meta" {
				path = dirs.ExportMeta
			}
			if err := os.RemoveAll(path); err != nil {
				testutil.FailErr(t, "os.RemoveAll failed", err)
			}
			s, m, ok, err := f.ExistingScratchExportDirs(t.Context(), "s")
			if err != nil || ok || s != "" || m != "" {
				t.Fatalf("reclaimed pair returned %q %q %t %v", s, m, ok, err)
			}
			if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("missing folder was recreated: %v", err)
			}
			if err := os.Symlink(t.TempDir(), path); err != nil {
				testutil.FailErr(t, "os.Symlink failed", err)
			}
			s, m, ok, err = f.ExistingScratchExportDirs(t.Context(), "s")
			if err == nil || ok || s != "" || m != "" {
				t.Fatalf("substituted pair returned %q %q %t %v", s, m, ok, err)
			}
		})
	}
}
