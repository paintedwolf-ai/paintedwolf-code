package session

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerResultPublishedBytesReadsEffectiveEndState(t *testing.T) {
	ctx := t.Context()
	branch := t.TempDir()
	storage := t.TempDir()
	blobs := sourceblob.New(filepath.Join(storage, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(storage, "manifests"))
	roots := []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}

	writeFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(branch, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(body), 0o644))
	}

	writeFile("item/nested/leaf.txt", "baseline-leaf")
	writeFile("keep.txt", "before")
	writeFile("untouched.txt", "same")

	baselinePath, err := store.Capture(ctx, "worker", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture baseline", err)

	testutil.FailErr(t, "remove item dir", os.RemoveAll(filepath.Join(branch, "item")))
	testutil.FailErr(t, "replace item with symlink", os.Symlink("target", filepath.Join(branch, "item")))
	writeFile("keep.txt", "after")
	writeFile("added.txt", "added")

	capture, err := store.CaptureOverlay(ctx, "worker", baselinePath, roots, branch)
	testutil.FailErr(t, "capture overlay", err)

	result := &WorkerResult{
		task: &api.WorkerTask{
			WorkspaceBaselinePath: baselinePath,
			WorkspaceOverlayPath:  capture.Path,
		},
		evidence: workspace.BranchEvidence{Roots: roots},
		capture:  true,
	}

	// Path below a replaced parent that existed in baseline is an explicit deletion.
	body, present, err := result.PublishedBytes(ctx, "root", "item/nested/leaf.txt")
	testutil.FailErr(t, "published bytes for replaced descendant", err)
	if present || body != nil {
		t.Fatalf("replaced descendant: got (%q, %v), want (nil, false)", body, present)
	}

	// Path not in the result returns an error.
	for _, missing := range []string{"untouched.txt", "unknown.txt", "item/never-existed.txt"} {
		if _, _, err := result.PublishedBytes(ctx, "root", missing); err == nil {
			t.Errorf("PublishedBytes(%q): expected error for absent path, got nil", missing)
		}
	}

	// Ordinary changed and added files return their published bytes.
	for rel, want := range map[string]string{"keep.txt": "after", "added.txt": "added"} {
		got, present, err := result.PublishedBytes(ctx, "root", rel)
		testutil.FailErr(t, "published bytes for "+rel, err)
		if !present || string(got) != want {
			t.Fatalf("PublishedBytes(%q): got (%q, %v), want (%q, true)", rel, got, present, want)
		}
	}

	// Non-regular replacement entry returns an error.
	if _, _, err := result.PublishedBytes(ctx, "root", "item"); err == nil {
		t.Fatalf("PublishedBytes(item): expected error for symlink entry, got nil")
	}
}

func TestWorkerResultPublishedBytesIgnoresRawRowsBelowReplacedParent(t *testing.T) {
	ctx := t.Context()
	branch := t.TempDir()
	storage := t.TempDir()
	blobs := sourceblob.New(filepath.Join(storage, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(storage, "manifests"))
	roots := []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}

	testutil.FailErr(t, "mkdir item", os.MkdirAll(filepath.Join(branch, "item"), 0o755))
	testutil.FailErr(t, "write child", os.WriteFile(filepath.Join(branch, "item", "child.txt"), []byte("baseline"), 0o644))
	testutil.FailErr(t, "write changed", os.WriteFile(filepath.Join(branch, "changed.txt"), []byte("before"), 0o644))

	baselinePath, err := store.Capture(ctx, "worker", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture baseline", err)

	testutil.FailErr(t, "remove item", os.RemoveAll(filepath.Join(branch, "item")))
	testutil.FailErr(t, "symlink item", os.Symlink("elsewhere", filepath.Join(branch, "item")))
	testutil.FailErr(t, "modify changed", os.WriteFile(filepath.Join(branch, "changed.txt"), []byte("after"), 0o644))

	capture, err := store.CaptureOverlay(ctx, "worker", baselinePath, roots, branch)
	testutil.FailErr(t, "capture overlay", err)

	// Inject raw rows below the replaced parent (as legacy captures could write):
	// one shadowing a baseline child with content, and one extra non-baseline child.
	hiddenBody := []byte("leaked-through-link")
	sum := sha256.Sum256(hiddenBody)
	hiddenSHA := hex.EncodeToString(sum[:])
	_, _, _, err = blobs.Put(ctx, hiddenSHA, hiddenBody)
	testutil.FailErr(t, "store hidden blob", err)
	testutil.FailErr(t, "make overlay writable", os.Chmod(capture.Path, 0o600))
	dbConn, err := sql.Open("sqlite", capture.Path)
	testutil.FailErr(t, "open overlay db", err)
	defer func() { _ = dbConn.Close() }()
	_, err = dbConn.ExecContext(ctx, `
		INSERT OR REPLACE INTO files (root_id, scope_rel, path, size, mtime_ns, mode, sha256, opaque, deleted, link_target)
		VALUES
			('root', 'item/child.txt', 'item/child.txt', 19, 0, ?, ?, 0, 0, ''),
			('root', 'item/extra.txt', 'item/extra.txt', 19, 0, ?, ?, 0, 0, '')
	`, uint32(0o644), hiddenSHA, uint32(0o644), hiddenSHA)
	testutil.FailErr(t, "inject hidden overlay rows", err)
	testutil.FailErr(t, "close overlay db", dbConn.Close())
	testutil.FailErr(t, "restore overlay permissions", os.Chmod(capture.Path, 0o400))

	result := &WorkerResult{
		task: &api.WorkerTask{
			WorkspaceBaselinePath: baselinePath,
			WorkspaceOverlayPath:  capture.Path,
		},
		evidence: workspace.BranchEvidence{Roots: roots},
		capture:  true,
	}

	// Baseline child below replaced parent must be reported as deleted, never returning raw row bytes.
	body, present, err := result.PublishedBytes(ctx, "root", "item/child.txt")
	testutil.FailErr(t, "published bytes for shadowed baseline child", err)
	if present || body != nil {
		t.Fatalf("shadowed baseline child: got (%q, %v), want (nil, false)", body, present)
	}

	// Non-baseline child below replaced parent is not part of the result and must return an error.
	if _, _, err := result.PublishedBytes(ctx, "root", "item/extra.txt"); err == nil {
		t.Fatalf("extra child below replaced parent: expected error, got nil")
	}

	// Unrelated changed file still returns its published bytes.
	got, present, err := result.PublishedBytes(ctx, "root", "changed.txt")
	testutil.FailErr(t, "published bytes for changed.txt", err)
	if !present || string(got) != "after" {
		t.Fatalf("changed.txt: got (%q, %v), want (%q, true)", got, present, "after")
	}
}
