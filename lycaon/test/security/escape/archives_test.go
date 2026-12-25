// Package escape holds the permanent adversarial escape suite testing
// the threat model's distrusted inputs against each host security boundary.
package escape

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func captureDraftLink(t *testing.T, linkRel, linkTarget string) (string, backup.Manifest, error) {
	t.Helper()
	ctx := t.Context()
	configDir := t.TempDir()
	dbPath := filepath.Join(configDir, "store.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)

	targetFile := filepath.Join(configDir, "drafts", "project-1", "scripts", "run")
	testutil.FailErr(t, "mkdir scripts", os.MkdirAll(filepath.Dir(targetFile), 0o700))
	testutil.FailErr(t, "write script", os.WriteFile(targetFile, []byte("#!/bin/sh\necho ok\n"), 0o755))

	linkAbs := filepath.Join(configDir, filepath.FromSlash(linkRel))
	testutil.FailErr(t, "mkdir link parent", os.MkdirAll(filepath.Dir(linkAbs), 0o700))
	testutil.FailErr(t, "create symlink", os.Symlink(linkTarget, linkAbs))

	archiveFile := filepath.Join(t.TempDir(), "backup.zip")
	manifest, err := backup.Create(ctx, backup.CreateOpts{
		ConfigDir:         configDir,
		SQLDB:             sqlDB,
		DBPath:            dbPath,
		AppVersion:        "test",
		SchemaUserVersion: db.SchemaVersion,
	}, archiveFile)
	return archiveFile, manifest, err
}

func buildArchiveWithDraftSymlink(t *testing.T, linkRel, linkTarget string) (string, backup.Manifest) {
	t.Helper()
	path, manifest, err := captureDraftLink(t, linkRel, linkTarget)
	testutil.FailErr(t, "create backup archive", err)
	return path, manifest
}

func freshRestoreTarget(t *testing.T) (configDir string, dbPath string) {
	t.Helper()
	configDir = t.TempDir()
	dbPath = filepath.Join(configDir, "store.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testutil.FailErr(t, "close target store", sqlDB.Close())
	sentinel := filepath.Join(configDir, "drafts", "existing.txt")
	testutil.FailErr(t, "mkdir sentinel", os.MkdirAll(filepath.Dir(sentinel), 0o700))
	testutil.FailErr(t, "write sentinel", os.WriteFile(sentinel, []byte("untouched"), 0o600))
	return configDir, dbPath
}

// Keep payload integrity valid so Stage must evaluate the target itself.
func archiveWithReplacedLink(t *testing.T, path string, manifest backup.Manifest, linkRel, target string) string {
	t.Helper()
	manifest.Files = slices.Clone(manifest.Files)
	for i, entry := range manifest.Files {
		if entry.RelPath == linkRel {
			manifest.Files[i].Size = int64(len(target))
			manifest.Files[i].SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(target)))
		}
	}
	raw, err := json.Marshal(manifest)
	testutil.FailErr(t, "encode archive manifest", err)
	source, err := zip.OpenReader(path)
	testutil.FailErr(t, "open source archive", err)
	out, err := os.CreateTemp(t.TempDir(), "backup-*.zip")
	testutil.FailErr(t, "create archive", err)
	writer := zip.NewWriter(out)
	for _, entry := range source.File {
		var body []byte
		switch entry.Name {
		case "manifest.json":
			body = raw
		case linkRel:
			body = []byte(target)
		default:
			testutil.FailErr(t, "copy archive entry", writer.Copy(entry))
			continue
		}
		dst, err := writer.Create(entry.Name)
		testutil.FailErr(t, "create archive entry", err)
		_, err = dst.Write(body)
		testutil.FailErr(t, "write archive entry", err)
	}
	testutil.FailErr(t, "close source", source.Close())
	testutil.FailErr(t, "finish archive", writer.Close())
	testutil.FailErr(t, "close archive", out.Close())
	return out.Name()
}

func TestBackupRejectsUnsafeSymlinkTargets(t *testing.T) {
	t.Parallel()
	const linkRel = "drafts/project-1/run"
	path, manifest := buildArchiveWithDraftSymlink(t, linkRel, "scripts/run")
	for name, target := range map[string]string{
		"absolute":                 filepath.Join(t.TempDir(), "outside"),
		"direct parent traversal":  "../../../outside",
		"nested parent traversal":  "scripts/../../outside",
		"in-root parent traversal": "scripts/../scripts/run",
	} {
		t.Run(name+"/capture", func(t *testing.T) {
			t.Parallel()
			dest, _, err := captureDraftLink(t, linkRel, target)
			if !errors.Is(err, backup.ErrCaptureIncomplete) || !strings.Contains(err.Error(), linkRel) {
				t.Fatalf("capture of unsafe link %q: %v", target, err)
			}
			if _, err := os.Lstat(dest); !os.IsNotExist(err) {
				t.Fatalf("unsafe archive published: %v", err)
			}
		})
		t.Run(name+"/restore", func(t *testing.T) {
			t.Parallel()
			archive := archiveWithReplacedLink(t, path, manifest, linkRel, target)
			restoreDir, dbPath := freshRestoreTarget(t)
			_, err := backup.Stage(t.Context(), backup.StageOpts{
				ConfigDir:     restoreDir,
				DBPath:        dbPath,
				ArchivePath:   archive,
				SchemaVersion: db.SchemaVersion,
			})
			if !errors.Is(err, backup.ErrInvalid) || !strings.Contains(err.Error(), linkRel) {
				t.Fatalf("restore of unsafe link %q: %v", target, err)
			}
			if _, err := os.Lstat(backup.PendingMarkerPath(restoreDir)); !os.IsNotExist(err) {
				t.Fatalf("pending marker published despite rejected symlink: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(restoreDir, "drafts", "existing.txt"))
			testutil.FailErr(t, "read existing sentinel", err)
			if string(got) != "untouched" {
				t.Fatalf("live config modified before publication: %q", got)
			}
		})
	}
}

// Backup archive with a valid relative symlink inside the restore root
// restores the link unchanged.
func TestRestoreKeepsValidRelativeSymlink(t *testing.T) {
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

// Intermediate alias: an existing intermediate symlink inside the
// restore root that resolves outside fails the whole restore before publication.
func TestRestoreRejectsIntermediateAliasEscapingRoot(t *testing.T) {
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

// Alias/.. resolution order: an existing symlink whose raw target is
// "alias/.." where "alias" points outside the restore root must follow "alias"
// before applying ".." (matching kernel resolution, not lexical Clean) and fail
// the whole restore before publication.
func TestRestoreResolvesAliasBeforeDotDot(t *testing.T) {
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

// Missing destination semantics: a valid relative symlink whose target
// does not yet exist on disk inside the restore root still restores unchanged.
func TestRestoreKeepsRelativeSymlinkToMissingDestination(t *testing.T) {
	t.Parallel()
	const linkRel = "drafts/project-1/future-link"
	const linkTarget = "scripts/not-yet-created"
	path, manifest := buildArchiveWithDraftSymlink(t, linkRel, "scripts/run")
	archiveFile := archiveWithReplacedLink(t, path, manifest, linkRel, linkTarget)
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
