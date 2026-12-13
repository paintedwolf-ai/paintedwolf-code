// Package escape holds the permanent adversarial escape suite (C11) testing
// the threat model's distrusted inputs against each host security boundary.
package escape

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/testutil"
)

func buildArchiveWithDraftSymlink(t *testing.T, linkRel, linkTarget string) (archiveFile string, sourceConfig string) {
	t.Helper()
	ctx := t.Context()
	configDir := t.TempDir()
	dbPath := filepath.Join(configDir, "store.db")
	sqlDB, err := db.Open(dbPath)
	testutil.FailErr(t, "open store", err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	targetFile := filepath.Join(configDir, "drafts", "project-1", "scripts", "run")
	testutil.FailErr(t, "mkdir scripts", os.MkdirAll(filepath.Dir(targetFile), 0o700))
	testutil.FailErr(t, "write script", os.WriteFile(targetFile, []byte("#!/bin/sh\necho ok\n"), 0o755))

	linkAbs := filepath.Join(configDir, filepath.FromSlash(linkRel))
	testutil.FailErr(t, "mkdir link parent", os.MkdirAll(filepath.Dir(linkAbs), 0o700))
	testutil.FailErr(t, "create symlink", os.Symlink(linkTarget, linkAbs))

	archiveFile = filepath.Join(t.TempDir(), "backup.zip")
	_, err = backup.Create(ctx, backup.CreateOpts{
		ConfigDir:         configDir,
		SQLDB:             sqlDB,
		DBPath:            dbPath,
		AppVersion:        "test",
		SchemaUserVersion: db.SchemaVersion,
	}, archiveFile)
	testutil.FailErr(t, "create backup archive", err)
	return archiveFile, configDir
}

func freshRestoreTarget(t *testing.T) (configDir string, dbPath string) {
	t.Helper()
	configDir = t.TempDir()
	dbPath = filepath.Join(configDir, "store.db")
	sqlDB, err := db.Open(dbPath)
	testutil.FailErr(t, "open target store", err)
	testutil.FailErr(t, "close target store", sqlDB.Close())
	sentinel := filepath.Join(configDir, "drafts", "existing.txt")
	testutil.FailErr(t, "mkdir sentinel", os.MkdirAll(filepath.Dir(sentinel), 0o700))
	testutil.FailErr(t, "write sentinel", os.WriteFile(sentinel, []byte("untouched"), 0o600))
	return configDir, dbPath
}

// C11 B1: Backup archive containing a symbolic link with an absolute target
// fails the whole restore before publication, naming the archive entry.
func TestArchiveEscapeB1_AbsoluteSymlinkTargetRejected(t *testing.T) {
	t.Parallel()
	const linkRel = "drafts/project-1/escape-abs"
	archiveFile, _ := buildArchiveWithDraftSymlink(t, linkRel, "/etc/passwd")
	restoreDir, dbPath := freshRestoreTarget(t)

	_, err := backup.Stage(t.Context(), backup.StageOpts{
		ConfigDir:     restoreDir,
		DBPath:        dbPath,
		ArchivePath:   archiveFile,
		SchemaVersion: db.SchemaVersion,
	})
	if err == nil {
		t.Fatal("Stage accepted backup archive with absolute symlink target")
	}
	if !strings.Contains(err.Error(), linkRel) {
		t.Fatalf("Stage error %q does not name archive entry %q", err.Error(), linkRel)
	}
	if _, statErr := os.Lstat(backup.PendingMarkerPath(restoreDir)); !os.IsNotExist(statErr) {
		t.Fatalf("pending marker published despite rejected symlink: %v", statErr)
	}
	got, readErr := os.ReadFile(filepath.Join(restoreDir, "drafts", "existing.txt"))
	testutil.FailErr(t, "read existing sentinel", readErr)
	if string(got) != "untouched" {
		t.Fatalf("live config modified before publication: %q", got)
	}
}

// C11 B2: Backup archive containing a symbolic link with a ".." component or
// resolving outside the restore root fails the whole restore before publication.
func TestArchiveEscapeB2_ParentTraversalSymlinkTargetRejected(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		target string
	}{
		{name: "direct parent traversal", target: "../../../etc/passwd"},
		{name: "nested parent traversal", target: "scripts/../../outside"},
		{name: "in-root parent traversal component", target: "scripts/../scripts/run"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const linkRel = "drafts/project-1/escape-dotdot"
			archiveFile, _ := buildArchiveWithDraftSymlink(t, linkRel, tc.target)
			restoreDir, dbPath := freshRestoreTarget(t)

			_, err := backup.Stage(t.Context(), backup.StageOpts{
				ConfigDir:     restoreDir,
				DBPath:        dbPath,
				ArchivePath:   archiveFile,
				SchemaVersion: db.SchemaVersion,
			})
			if err == nil {
				t.Fatalf("Stage accepted backup archive with symlink target %q", tc.target)
			}
			if !strings.Contains(err.Error(), linkRel) {
				t.Fatalf("Stage error %q does not name archive entry %q", err.Error(), linkRel)
			}
			if _, statErr := os.Lstat(backup.PendingMarkerPath(restoreDir)); !os.IsNotExist(statErr) {
				t.Fatalf("pending marker published despite rejected symlink: %v", statErr)
			}
		})
	}
}

// C11 B3: Backup archive with a valid relative symlink inside the restore root
// restores the link unchanged.
func TestArchiveEscapeB3_ValidRelativeSymlinkRestoredUnchanged(t *testing.T) {
	t.Parallel()
	const linkRel = "drafts/project-1/run"
	const linkTarget = "scripts/run"
	archiveFile, _ := buildArchiveWithDraftSymlink(t, linkRel, linkTarget)
	restoreDir, dbPath := freshRestoreTarget(t)

	for _, dir := range localdata.BackupRelDirs() {
		testutil.FailErr(t, "clear "+dir, os.RemoveAll(filepath.Join(restoreDir, dir)))
	}
	_, err := backup.Stage(t.Context(), backup.StageOpts{
		ConfigDir:     restoreDir,
		DBPath:        dbPath,
		ArchivePath:   archiveFile,
		SchemaVersion: db.SchemaVersion,
	})
	testutil.FailErr(t, "stage valid archive", err)
	testutil.FailErr(t, "apply valid archive", backup.ApplyPending(t.Context(), restoreDir))

	gotTarget, err := os.Readlink(filepath.Join(restoreDir, filepath.FromSlash(linkRel)))
	testutil.FailErr(t, "readlink restored symlink", err)
	if gotTarget != linkTarget {
		t.Fatalf("restored symlink target = %q, want %q", gotTarget, linkTarget)
	}
}

// C11 B2 (intermediate alias): An existing intermediate symlink inside the
// restore root that resolves outside fails the whole restore before publication.
func TestArchiveEscapeB2_IntermediateAliasEscapingRootRejected(t *testing.T) {
	t.Parallel()
	const linkRel = "drafts/project-1/run"
	archiveFile, _ := buildArchiveWithDraftSymlink(t, linkRel, "scripts/run")
	restoreDir, dbPath := freshRestoreTarget(t)
	outside := t.TempDir()

	// Seed an existing intermediate symlink drafts/project-1/scripts -> outside.
	aliasParent := filepath.Join(restoreDir, "drafts", "project-1")
	testutil.FailErr(t, "mkdir alias parent", os.MkdirAll(aliasParent, 0o700))
	testutil.FailErr(t, "create outside intermediate alias", os.Symlink(outside, filepath.Join(aliasParent, "scripts")))

	_, err := backup.Stage(t.Context(), backup.StageOpts{
		ConfigDir:     restoreDir,
		DBPath:        dbPath,
		ArchivePath:   archiveFile,
		SchemaVersion: db.SchemaVersion,
	})
	if err == nil {
		t.Fatal("Stage accepted symlink resolving outside restore root via intermediate alias")
	}
	if !strings.Contains(err.Error(), linkRel) {
		t.Fatalf("Stage error %q does not name archive entry %q", err.Error(), linkRel)
	}
	if _, statErr := os.Lstat(backup.PendingMarkerPath(restoreDir)); !os.IsNotExist(statErr) {
		t.Fatalf("pending marker published despite intermediate alias escape: %v", statErr)
	}
	got, readErr := os.ReadFile(filepath.Join(restoreDir, "drafts", "existing.txt"))
	testutil.FailErr(t, "read existing sentinel", readErr)
	if string(got) != "untouched" {
		t.Fatalf("live config modified before publication: %q", got)
	}
}

// C11 B2 (alias/.. resolution order): An existing symlink whose raw target is
// "alias/.." where "alias" points outside the restore root must follow "alias"
// before applying ".." (matching kernel resolution, not lexical Clean) and fail
// the whole restore before publication.
func TestArchiveEscapeB2_IntermediateAliasDotDotFailsBeforePublication(t *testing.T) {
	t.Parallel()
	const linkRel = "drafts/project-1/run"
	archiveFile, _ := buildArchiveWithDraftSymlink(t, linkRel, "tricky/target")
	restoreDir, dbPath := freshRestoreTarget(t)
	outside := t.TempDir()

	// Seed drafts/project-1/alias -> outside and drafts/project-1/tricky -> alias/..
	// Lexical filepath.Clean would collapse "alias/.." to ".", hiding the escape.
	aliasParent := filepath.Join(restoreDir, "drafts", "project-1")
	testutil.FailErr(t, "mkdir alias parent", os.MkdirAll(aliasParent, 0o700))
	testutil.FailErr(t, "create outside alias", os.Symlink(outside, filepath.Join(aliasParent, "alias")))
	testutil.FailErr(t, "create alias/.. symlink", os.Symlink("alias/..", filepath.Join(aliasParent, "tricky")))

	_, err := backup.Stage(t.Context(), backup.StageOpts{
		ConfigDir:     restoreDir,
		DBPath:        dbPath,
		ArchivePath:   archiveFile,
		SchemaVersion: db.SchemaVersion,
	})
	if err == nil {
		t.Fatal("Stage accepted symlink resolving through alias/.. outside restore root")
	}
	if !strings.Contains(err.Error(), linkRel) {
		t.Fatalf("Stage error %q does not name archive entry %q", err.Error(), linkRel)
	}
	if _, statErr := os.Lstat(backup.PendingMarkerPath(restoreDir)); !os.IsNotExist(statErr) {
		t.Fatalf("pending marker published despite alias/.. escape: %v", statErr)
	}
	got, readErr := os.ReadFile(filepath.Join(restoreDir, "drafts", "existing.txt"))
	testutil.FailErr(t, "read existing sentinel", readErr)
	if string(got) != "untouched" {
		t.Fatalf("live config modified before publication: %q", got)
	}
}

// C11 B3 (missing destination semantics): A valid relative symlink whose target
// does not yet exist on disk inside the restore root still restores unchanged.
func TestArchiveEscapeB3_ValidRelativeSymlinkToMissingDestinationRestored(t *testing.T) {
	t.Parallel()
	const linkRel = "drafts/project-1/future-link"
	const linkTarget = "scripts/not-yet-created"
	archiveFile, _ := buildArchiveWithDraftSymlink(t, linkRel, linkTarget)
	restoreDir, dbPath := freshRestoreTarget(t)

	for _, dir := range localdata.BackupRelDirs() {
		testutil.FailErr(t, "clear "+dir, os.RemoveAll(filepath.Join(restoreDir, dir)))
	}
	_, err := backup.Stage(t.Context(), backup.StageOpts{
		ConfigDir:     restoreDir,
		DBPath:        dbPath,
		ArchivePath:   archiveFile,
		SchemaVersion: db.SchemaVersion,
	})
	testutil.FailErr(t, "stage archive with missing relative symlink target", err)
	testutil.FailErr(t, "apply archive", backup.ApplyPending(t.Context(), restoreDir))

	gotTarget, err := os.Readlink(filepath.Join(restoreDir, filepath.FromSlash(linkRel)))
	testutil.FailErr(t, "readlink restored symlink", err)
	if gotTarget != linkTarget {
		t.Fatalf("restored symlink target = %q, want %q", gotTarget, linkTarget)
	}
}
