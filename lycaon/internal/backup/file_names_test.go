package backup_test

import (
	"archive/zip"
	"bytes"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

func newLocalUnsealedJob(t *testing.T) (root, tree string, opts backup.CreateOpts) {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	root = testbaseline.DataDir(t, database)
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs(id,project_id,agent_type,prompt,brief,created_at) VALUES('job',?,'implementer','work','work','2026-01-01T00:00:00Z')`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "insert worker", err)
	baselineTree := t.TempDir()
	testutil.FailErr(t, "seed baseline", os.WriteFile(filepath.Join(baselineTree, "base.txt"), []byte("original"), 0o600))
	manifest := testbaseline.Durable(t, "primary", database, "job", baselineTree)
	id, err := workspacebaseline.ID(manifest)
	testutil.FailErr(t, "resolve baseline", err)
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_baseline_id=?,workspace_relpath=? WHERE id='job'`, id, "worker-branches/"+placedKey+"/job")
	testutil.FailErr(t, "publish workspace", err)

	tree = filepath.Join(enginepaths.WorkerBranchesRootUnder(root), placedKey, "job")
	testutil.FailErr(t, "create tree", os.MkdirAll(tree, 0o700))
	meta := workspace.JobMeta{SnapshotComplete: true, Roots: []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: "/project", IsPrimary: true}}}
	testutil.FailErr(t, "write layout", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(tree), meta))

	opts = backup.CreateOpts{
		ConfigDir:         root,
		DBPath:            filepath.Join(root, "store.db"),
		SQLDB:             database,
		AppVersion:        "test",
		SchemaUserVersion: db.SchemaVersion,
	}
	return root, tree, opts
}

func snapshotTreeFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	testutil.FailErr(t, "walk "+dir, filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			out[filepath.ToSlash(rel)] = "symlink:" + target
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = string(raw)
		return nil
	}))
	return out
}

func TestBackupAndRestorePreserveBackslashNamesInLocalAndPlacedTrees(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("backslash is a path separator on Windows")
	}

	seedNames := func(t *testing.T, tree string) {
		t.Helper()
		testutil.FailErr(t, "write a\\b.txt", os.WriteFile(filepath.Join(tree, `a\b.txt`), []byte("backslash file\n"), 0o600))
		testutil.FailErr(t, "mkdir c\\d", os.MkdirAll(filepath.Join(tree, `c\d`), 0o700))
		testutil.FailErr(t, "write c\\d/nested.txt", os.WriteFile(filepath.Join(tree, `c\d`, "nested.txt"), []byte("inside backslash folder\n"), 0o600))
		testutil.FailErr(t, "write plain.txt", os.WriteFile(filepath.Join(tree, "plain.txt"), []byte("ordinary file\n"), 0o600))
	}

	t.Run("local", func(t *testing.T) {
		t.Parallel()
		_, tree, opts := newLocalUnsealedJob(t)
		seedNames(t, tree)
		want := snapshotTreeFiles(t, tree)

		archive := filepath.Join(t.TempDir(), "local-backslash.zip")
		_, err := backup.Create(t.Context(), opts, archive)
		testutil.FailErr(t, "create local backup", err)

		restored := t.TempDir()
		_, err = backup.Stage(t.Context(), backup.StageOpts{ConfigDir: restored, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
		testutil.FailErr(t, "stage local backup", err)
		testutil.FailErr(t, "apply local backup", backup.ApplyPending(t.Context(), restored))

		got := snapshotTreeFiles(t, filepath.Join(enginepaths.WorkerBranchesRootUnder(restored), placedKey, "job"))
		if !maps.Equal(got, want) {
			t.Fatalf("restored local tree = %v, want %v", got, want)
		}
	})

	t.Run("placed", func(t *testing.T) {
		t.Parallel()
		job := newPlacedJob(t)
		seedNames(t, job.tree)
		want := snapshotTreeFiles(t, job.tree)

		archive := filepath.Join(t.TempDir(), "placed-backslash.zip")
		_, err := backup.Create(t.Context(), job.opts, archive)
		testutil.FailErr(t, "create placed backup", err)

		restored := t.TempDir()
		_, err = backup.Stage(t.Context(), backup.StageOpts{ConfigDir: restored, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
		testutil.FailErr(t, "stage placed backup", err)
		testutil.FailErr(t, "apply placed backup", backup.ApplyPending(t.Context(), restored))

		got := snapshotTreeFiles(t, filepath.Join(enginepaths.WorkerBranchesRootUnder(restored), placedKey, "job"))
		if !maps.Equal(got, want) {
			t.Fatalf("restored placed tree = %v, want %v", got, want)
		}
	})
}

func TestBackupRefusesUnstorableNonUTF8Name(t *testing.T) {
	t.Parallel()
	_, tree, opts := newLocalUnsealedJob(t)
	badName := "bad\xffname.txt"
	if err := os.WriteFile(filepath.Join(tree, badName), []byte("non-utf8\n"), 0o600); err != nil {
		if errors.Is(err, syscall.EILSEQ) || errors.Is(err, syscall.EINVAL) {
			t.Skipf("filesystem rejects non-UTF-8 filenames: %v", err)
		}
		testutil.FailErr(t, "write non-utf8 file", err)
	}

	archive := filepath.Join(t.TempDir(), "non-utf8.zip")
	_, err := backup.Create(t.Context(), opts, archive)
	if !errors.Is(err, backup.ErrCaptureIncomplete) {
		t.Fatalf("Create err = %v, want ErrCaptureIncomplete", err)
	}
	if !strings.Contains(err.Error(), `\xff`) && !strings.Contains(err.Error(), badName) {
		t.Fatalf("Create err = %q, want offending entry name", err.Error())
	}
}

func TestRestoreRefusesEscapingAndUnstorableArchivePaths(t *testing.T) {
	t.Parallel()
	for _, badPath := range []string{
		"../escape.txt",
		"drafts/../escape.txt",
		"/etc/passwd",
		"drafts/p/bad\xffname.txt",
		"",
		".",
	} {
		if backup.RestorableRelPath(badPath) {
			t.Errorf("RestorableRelPath(%q) = true, want false", badPath)
		}
	}

	_, tree, opts := newLocalUnsealedJob(t)
	const prefix = "worker-branches/" + placedKey + "/job/"
	const original = prefix + "payload.txt"
	testutil.FailErr(t, "write payload", os.WriteFile(filepath.Join(tree, "payload.txt"), []byte("saved"), 0o600))
	raw, _, err := createTestArchive(t, t.Context(), opts)
	testutil.FailErr(t, "create backup", err)

	for _, tc := range []struct {
		name, path string
		valid      bool
	}{
		{"renamed", prefix + "renamed.txt", true},
		{"replacement character", prefix + "bad\ufffdname.txt", true},
		{"parent", "../escape.txt", false},
		{"worker traversal", prefix + "../../escape.txt", false},
		{"absolute", "/abs/escape.txt", false},
		{"invalid encoding", prefix + "bad\xffname.txt", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			archive := renameTestEntry(t, raw, original, tc.path)
			root := t.TempDir()
			_, err := backup.Stage(t.Context(), backup.StageOpts{
				ConfigDir: root, ArchivePath: writeTempArchive(t, archive), SchemaVersion: db.SchemaVersion,
			})
			if tc.valid {
				testutil.FailErr(t, "stage renamed file", err)
				testutil.FailErr(t, "restore renamed file", backup.ApplyPending(t.Context(), root))
				got := snapshotTreeFiles(t, filepath.Join(enginepaths.WorkerBranchesRootUnder(root), placedKey, "job"))
				if !maps.Equal(got, map[string]string{filepath.Base(tc.path): "saved"}) {
					t.Fatalf("restored tree: %v", got)
				}
				return
			}
			var invalid *backup.InvalidError
			if !errors.As(err, &invalid) {
				t.Fatalf("Stage(%q) err = %v, want *backup.InvalidError", tc.path, err)
			}
			if _, err := os.Stat(backup.PendingMarkerPath(root)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("unexpected pending restore: %v", err)
			}
		})
	}
}

func renameTestEntry(t *testing.T, raw []byte, from, to string) []byte {
	t.Helper()
	// JSON replaces invalid UTF-8 with U+FFFD. The otherwise identical
	// replacement-character control must restore, while the raw name must fail.
	updated := rewriteTestManifest(t, raw, func(m *backup.Manifest) {
		for i := range m.Files {
			if m.Files[i].RelPath == from {
				m.Files[i].RelPath = to
				return
			}
		}
		t.Fatalf("no manifest record for %q", from)
	})
	zr, err := zip.NewReader(bytes.NewReader(updated), int64(len(updated)))
	testutil.FailErr(t, "open archive", err)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	changed := 0
	for _, entry := range zr.File {
		if entry.Name == from {
			entry.Name = to
			changed++
		}
		testutil.FailErr(t, "copy entry", zw.Copy(entry))
	}
	testutil.FailErr(t, "close archive", zw.Close())
	if changed != 1 {
		t.Fatalf("renamed %d payloads", changed)
	}
	return buf.Bytes()
}
