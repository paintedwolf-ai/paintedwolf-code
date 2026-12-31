package workspacebaseline_test

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

func writeFile(t *testing.T, path string, body []byte, mode os.FileMode) {
	t.Helper()
	testutil.FailErr(t, "mkdir "+filepath.Dir(path), os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write "+path, os.WriteFile(path, body, mode))
}

// TestOverlayCaptureRebuildsTheBranchExactly seals a worker's changes, drops the
// tree, rebuilds it, and checks the baseline comparison sees the same overlay.
func TestOverlayCaptureRebuildsTheBranchExactly(t *testing.T) {
	root := t.TempDir()
	project := t.TempDir()
	branch := filepath.Join(t.TempDir(), "branch")
	blobs := sourceblob.New(filepath.Join(root, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(root, "manifests"))

	large := bytes.Repeat([]byte("L"), workspacebaseline.MaxContentBytes+1)
	seed := map[string][]byte{
		"keep.txt":       []byte("keep\n"),
		"edit.txt":       []byte("before\n"),
		"gone.txt":       []byte("gone\n"),
		"tool.sh":        []byte("#!/bin/sh\n"),
		"big-keep.bin":   large,
		"big-edit.bin":   large,
		"nested/deep.md": []byte("# deep\n"),
	}
	for rel, body := range seed {
		mode := os.FileMode(0o644)
		if rel == "tool.sh" {
			mode = 0o755
		}
		writeFile(t, filepath.Join(project, rel), body, mode)
		writeFile(t, filepath.Join(branch, rel), body, mode)
	}
	testutil.FailErr(t, "symlink", os.Symlink("keep.txt", filepath.Join(branch, "alias")))
	testutil.FailErr(t, "project symlink", os.Symlink("keep.txt", filepath.Join(project, "alias")))
	baseline, err := store.Capture(t.Context(), "job", workspacebaseline.Branch(singleRoots(), branch))
	testutil.FailErr(t, "capture baseline", err)

	// The worker's changes: an edit, a large edit, a deletion, a new file, a
	// mode change, and a retargeted symlink.
	later := time.Now().Add(time.Minute)
	writeFile(t, filepath.Join(branch, "edit.txt"), []byte("after\n"), 0o644)
	bigEdited := append(append([]byte(nil), large...), 'X')
	writeFile(t, filepath.Join(branch, "big-edit.bin"), bigEdited, 0o644)
	testutil.FailErr(t, "delete", os.Remove(filepath.Join(branch, "gone.txt")))
	writeFile(t, filepath.Join(branch, "new/added.txt"), []byte("added\n"), 0o600)
	testutil.FailErr(t, "chmod", os.Chmod(filepath.Join(branch, "tool.sh"), 0o644))
	testutil.FailErr(t, "touch tool", os.Chtimes(filepath.Join(branch, "tool.sh"), later, later))
	testutil.FailErr(t, "retarget", os.Remove(filepath.Join(branch, "alias")))
	testutil.FailErr(t, "retarget", os.Symlink("edit.txt", filepath.Join(branch, "alias")))

	captured, err := store.CaptureOverlay(t.Context(), "job", baseline, singleRoots(), branch)
	testutil.FailErr(t, "capture overlay", err)
	if captured.Changed != 5 || captured.Deleted != 1 {
		t.Fatalf("overlay = %+v want 5 changed, 1 deleted", captured)
	}
	wantChanged := changedPaths(t, baseline, branch)

	testutil.FailErr(t, "drop tree", os.RemoveAll(branch))
	current := func(path string) string { return filepath.Join(project, filepath.FromSlash(path)) }
	report, err := workspacebaseline.Materialize(t.Context(), baseline, captured.Path, workspacebaseline.ContentStore(baseline), singleRoots(), branch, current)
	testutil.FailErr(t, "materialize", err)
	if len(report.Unavailable) != 0 || report.Deleted != 1 {
		t.Fatalf("report = %+v", report)
	}
	if !equalStrings(report.Substituted, []string{"big-keep.bin"}) {
		t.Fatalf("substituted = %v want [big-keep.bin]", report.Substituted)
	}

	assertBody(t, filepath.Join(branch, "keep.txt"), "keep\n")
	assertBody(t, filepath.Join(branch, "edit.txt"), "after\n")
	assertBody(t, filepath.Join(branch, "new/added.txt"), "added\n")
	assertBody(t, filepath.Join(branch, "nested/deep.md"), "# deep\n")
	if got, err := os.ReadFile(filepath.Join(branch, "big-edit.bin")); err != nil || !bytes.Equal(got, bigEdited) {
		t.Fatalf("large edit not restored: err=%v len=%d", err, len(got))
	}
	if got, err := os.ReadFile(filepath.Join(branch, "big-keep.bin")); err != nil || !bytes.Equal(got, large) {
		t.Fatalf("large stand-in not restored: err=%v len=%d", err, len(got))
	}
	if _, err := os.Lstat(filepath.Join(branch, "gone.txt")); !os.IsNotExist(err) {
		t.Fatalf("deleted path came back: %v", err)
	}
	if info, err := os.Stat(filepath.Join(branch, "tool.sh")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("mode change lost: %v %v", err, info)
	}
	if target, err := os.Readlink(filepath.Join(branch, "alias")); err != nil || target != "edit.txt" {
		t.Fatalf("symlink = %q err=%v", target, err)
	}
	if got := changedPaths(t, baseline, branch); !equalStrings(got, wantChanged) {
		t.Fatalf("rebuilt overlay = %v want %v", got, wantChanged)
	}
}

func TestMaterializeReportsMissingStandIns(t *testing.T) {
	root := t.TempDir()
	branch := filepath.Join(t.TempDir(), "branch")
	store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "manifests"))
	writeFile(t, filepath.Join(branch, "big.bin"), bytes.Repeat([]byte("B"), workspacebaseline.MaxContentBytes+1), 0o644)
	writeFile(t, filepath.Join(branch, "small.txt"), []byte("small\n"), 0o644)
	baseline, err := store.Capture(t.Context(), "job", workspacebaseline.Branch(singleRoots(), branch))
	testutil.FailErr(t, "capture baseline", err)
	testutil.FailErr(t, "drop tree", os.RemoveAll(branch))

	report, err := workspacebaseline.Materialize(t.Context(), baseline, "", workspacebaseline.ContentStore(baseline), singleRoots(), branch, func(string) string { return "" })
	testutil.FailErr(t, "materialize", err)
	if len(report.Unavailable) != 1 || report.Unavailable[0] != "big.bin" {
		t.Fatalf("unavailable = %v", report.Unavailable)
	}
	assertBody(t, filepath.Join(branch, "small.txt"), "small\n")
}

func TestOverlayCaptureKeepsRootQualifiedPaths(t *testing.T) {
	root := t.TempDir()
	branch := t.TempDir()
	roots := []projectroot.RootRef{{ID: "p", Label: "app", Path: t.TempDir(), IsPrimary: true}, {ID: "s", Label: "shared", Path: t.TempDir()}}
	for _, r := range roots {
		dir, err := projectroot.BranchDirForID(r.ID)
		testutil.FailErr(t, "root directory", err)
		writeFile(t, filepath.Join(branch, dir, "file.txt"), []byte("base\n"), 0o644)
	}
	store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "manifests"))
	baseline, err := store.Capture(t.Context(), "job", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture baseline", err)
	sharedDir, err := projectroot.BranchDirForID("s")
	testutil.FailErr(t, "shared dir", err)
	writeFile(t, filepath.Join(branch, sharedDir, "file.txt"), []byte("changed\n"), 0o644)

	captured, err := store.CaptureOverlay(t.Context(), "job", baseline, roots, branch)
	testutil.FailErr(t, "capture overlay", err)
	reader, err := workspacebaseline.Open(t.Context(), captured.Path, workspacebaseline.ContentStore(captured.Path))
	testutil.FailErr(t, "open overlay", err)
	defer func() { _ = reader.Close() }()
	if _, ok, err := reader.Lookup(t.Context(), "@shared/file.txt"); err != nil || !ok {
		t.Fatalf("qualified overlay row missing: ok=%v err=%v", ok, err)
	}
	testutil.FailErr(t, "drop tree", os.RemoveAll(branch))
	_, err = workspacebaseline.Materialize(t.Context(), baseline, captured.Path, workspacebaseline.ContentStore(baseline), roots, branch, func(string) string { return "" })
	testutil.FailErr(t, "materialize", err)
	assertBody(t, filepath.Join(branch, sharedDir, "file.txt"), "changed\n")
}

func TestEachChangeLocatesPathsInEveryRootAndAPathBelowAFile(t *testing.T) {
	root := t.TempDir()
	branch := t.TempDir()
	roots := []projectroot.RootRef{{ID: "p", Label: "app", Path: t.TempDir(), IsPrimary: true}, {ID: "s", Label: "shared", Path: t.TempDir()}}
	primaryDir, err := projectroot.BranchDirForID("p")
	testutil.FailErr(t, "primary dir", err)
	sharedDir, err := projectroot.BranchDirForID("s")
	testutil.FailErr(t, "shared dir", err)
	writeFile(t, filepath.Join(branch, primaryDir, "dir", "inner.txt"), []byte("base\n"), 0o644)
	writeFile(t, filepath.Join(branch, sharedDir, "file.txt"), []byte("base\n"), 0o644)
	store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "manifests"))
	baseline, err := store.Capture(t.Context(), "job", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture baseline", err)
	testutil.FailErr(t, "drop dir", os.RemoveAll(filepath.Join(branch, primaryDir, "dir")))
	writeFile(t, filepath.Join(branch, primaryDir, "dir"), []byte("a file now\n"), 0o644)
	writeFile(t, filepath.Join(branch, sharedDir, "file.txt"), []byte("changed\n"), 0o644)

	reader, err := workspacebaseline.Open(t.Context(), baseline, workspacebaseline.ContentStore(baseline))
	testutil.FailErr(t, "open baseline", err)
	defer func() { _ = reader.Close() }()
	got := map[string]workspacebaseline.BranchLocation{}
	testutil.FailErr(t, "each change", reader.EachChange(t.Context(), roots, branch, func(path string) error {
		location, err := workspacebaseline.LocateInBranch(roots, branch, path)
		got[path] = location
		return err
	}))
	want := map[string]workspacebaseline.BranchLocation{
		"dir/inner.txt":    {RootID: "p", Rel: "dir/inner.txt", Abs: filepath.Join(branch, primaryDir, "dir", "inner.txt")},
		"dir":              {RootID: "p", Rel: "dir", Abs: filepath.Join(branch, primaryDir, "dir")},
		"@shared/file.txt": {RootID: "s", Rel: "file.txt", Abs: filepath.Join(branch, sharedDir, "file.txt")},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("changes %+v, want %+v", got, want)
	}
	if _, err := workspacebaseline.LocateInBranch(roots, branch, "@missing/file.txt"); err == nil {
		t.Fatal("an unknown root must not locate")
	}
	single, err := workspacebaseline.LocateInBranch(roots[:1], branch, "file.txt")
	testutil.FailErr(t, "single root", err)
	if single.RootID != "p" || single.Rel != "file.txt" || single.Abs != filepath.Join(branch, "file.txt") {
		t.Fatalf("single root %+v", single)
	}
}

func changedPaths(t *testing.T, baselinePath, branch string) []string {
	t.Helper()
	reader, err := workspacebaseline.Open(t.Context(), baselinePath, workspacebaseline.ContentStore(baselinePath))
	testutil.FailErr(t, "open baseline", err)
	defer func() { _ = reader.Close() }()
	changed, err := reader.ChangeSet(t.Context(), singleRoots(), branch)
	testutil.FailErr(t, "changes", err)
	paths := make([]string, len(changed))
	for i, change := range changed {
		paths[i] = change.Path
	}
	return paths
}

func assertBody(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	testutil.FailErr(t, "read "+path, err)
	if string(got) != want {
		t.Fatalf("%s = %q want %q", path, got, want)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestOverlayCaptureIncludesGitignoredFiles(t *testing.T) {
	root := t.TempDir()
	branch := filepath.Join(t.TempDir(), "branch")
	blobs := sourceblob.New(filepath.Join(root, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(root, "manifests"))

	// Baseline has a gitignore ignoring build/ and vendor/.
	writeFile(t, filepath.Join(branch, ".gitignore"), []byte("build/\nvendor/\n"), 0o644)
	writeFile(t, filepath.Join(branch, "keep.txt"), []byte("keep\n"), 0o644)

	baseline, err := store.Capture(t.Context(), "job", workspacebaseline.Branch(singleRoots(), branch))
	testutil.FailErr(t, "capture baseline", err)

	// Worker creates files under build/ and modifies keep.txt.
	writeFile(t, filepath.Join(branch, "build/bundle.js"), []byte("console.log(1);\n"), 0o644)
	writeFile(t, filepath.Join(branch, "keep.txt"), []byte("keep changed\n"), 0o644)

	captured, err := store.CaptureOverlay(t.Context(), "job", baseline, singleRoots(), branch)
	testutil.FailErr(t, "capture overlay", err)

	// Both build/bundle.js and keep.txt must be included; overlay capture does not exclude gitignore.
	if captured.Changed != 2 || captured.Deleted != 0 {
		t.Fatalf("overlay = %+v want 2 changed, 0 deleted", captured)
	}
	changed := changedPaths(t, baseline, branch)
	want := []string{"build/bundle.js", "keep.txt"}
	if !equalStrings(changed, want) {
		t.Fatalf("changed = %v want %v", changed, want)
	}
}

func TestOverlayCaptureParallelCorrectness(t *testing.T) {
	root := t.TempDir()
	branch := filepath.Join(t.TempDir(), "branch")
	blobs := sourceblob.New(filepath.Join(root, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(root, "manifests"))

	// Baseline has 50 files.
	for i := 0; i < 50; i++ {
		writeFile(t, filepath.Join(branch, fmt.Sprintf("pkg/file-%d.txt", i)), []byte(fmt.Sprintf("initial %d\n", i)), 0o644)
	}

	baseline, err := store.Capture(t.Context(), "job", workspacebaseline.Branch(singleRoots(), branch))
	testutil.FailErr(t, "capture baseline", err)

	// In branch, modify 25 files, delete 10 files, and add 25 new files.
	for i := 0; i < 25; i++ {
		writeFile(t, filepath.Join(branch, fmt.Sprintf("pkg/file-%d.txt", i)), []byte(fmt.Sprintf("modified %d\n", i)), 0o644)
	}
	for i := 25; i < 35; i++ {
		_ = os.Remove(filepath.Join(branch, fmt.Sprintf("pkg/file-%d.txt", i)))
	}
	for i := 0; i < 25; i++ {
		writeFile(t, filepath.Join(branch, fmt.Sprintf("pkg/new-%d.txt", i)), []byte(fmt.Sprintf("new %d\n", i)), 0o644)
	}

	captured, err := store.CaptureOverlay(t.Context(), "job", baseline, singleRoots(), branch)
	testutil.FailErr(t, "capture overlay", err)

	if captured.Changed != 50 || captured.Deleted != 10 {
		t.Fatalf("overlay = %+v want 50 changed, 10 deleted", captured)
	}

	overlayReader, err := workspacebaseline.Open(t.Context(), captured.Path, blobs)
	testutil.FailErr(t, "open overlay", err)
	defer func() { _ = overlayReader.Close() }()

	// Verify modified files have new content.
	content, exists, err := overlayReader.Content(t.Context(), "pkg/file-0.txt")
	testutil.FailErr(t, "read content", err)
	if !exists || content != "modified 0\n" {
		t.Fatalf("pkg/file-0.txt = %q exists=%v", content, exists)
	}

	// Verify deleted file is recorded as tombstone.
	deletedFile, exists, err := overlayReader.Lookup(t.Context(), "pkg/file-25.txt")
	testutil.FailErr(t, "lookup deleted", err)
	if !exists || !deletedFile.Deleted {
		t.Fatalf("deleted file = %+v exists=%v want deleted", deletedFile, exists)
	}

	// Verify new file is recorded with exact sealed metadata size.
	newContent, exists, err := overlayReader.Content(t.Context(), "pkg/new-0.txt")
	testutil.FailErr(t, "read new content", err)
	if !exists || newContent != "new 0\n" {
		t.Fatalf("pkg/new-0.txt = %q exists=%v", newContent, exists)
	}
	newMeta, ok, err := overlayReader.Lookup(t.Context(), "pkg/new-0.txt")
	testutil.FailErr(t, "lookup new metadata", err)
	if !ok || newMeta.Size != int64(len(newContent)) {
		t.Fatalf("pkg/new-0.txt metadata size = %d (ok=%v), want %d", newMeta.Size, ok, len(newContent))
	}
}

func TestOverlayCaptureDetectsSameSizeEditWithRestoredMtime(t *testing.T) {
	root := t.TempDir()
	branch := filepath.Join(t.TempDir(), "branch")
	blobs := sourceblob.New(filepath.Join(root, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(root, "manifests"))

	target := filepath.Join(branch, "same.txt")
	writeFile(t, target, []byte("aaaa\n"), 0o644)
	beforeInfo, err := os.Stat(target)
	testutil.FailErr(t, "stat before", err)

	baseline, err := store.Capture(t.Context(), "job", workspacebaseline.Branch(singleRoots(), branch))
	testutil.FailErr(t, "capture baseline", err)

	writeFile(t, target, []byte("bbbb\n"), 0o644)
	testutil.FailErr(t, "restore mtime", os.Chtimes(target, beforeInfo.ModTime(), beforeInfo.ModTime()))

	captured, err := store.CaptureOverlay(t.Context(), "job", baseline, singleRoots(), branch)
	testutil.FailErr(t, "capture overlay", err)
	if captured.Changed != 1 || captured.Deleted != 0 {
		t.Fatalf("overlay after same-size mtime-restored edit = %+v, want 1 changed", captured)
	}
	overlayReader, err := workspacebaseline.Open(t.Context(), captured.Path, blobs)
	testutil.FailErr(t, "open overlay", err)
	defer func() { _ = overlayReader.Close() }()
	got, exists, err := overlayReader.Content(t.Context(), "same.txt")
	testutil.FailErr(t, "read same.txt", err)
	if !exists || got != "bbbb\n" {
		t.Fatalf("overlay same.txt = %q (exists=%v), want %q", got, exists, "bbbb\n")
	}
}

func TestVerifyDisposalAllowsFileReplacedByEmptyFolder(t *testing.T) {
	root := t.TempDir()
	branch := filepath.Join(t.TempDir(), "branch")
	blobs := sourceblob.New(filepath.Join(root, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(root, "manifests"))

	writeFile(t, filepath.Join(branch, "entry"), []byte("was-file\n"), 0o644)
	writeFile(t, filepath.Join(branch, "keep.txt"), []byte("keep\n"), 0o644)

	roots := singleRoots()
	baseline, err := store.Capture(t.Context(), "job", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture baseline", err)

	testutil.FailErr(t, "remove file", os.Remove(filepath.Join(branch, "entry")))
	testutil.FailErr(t, "replace with empty folder", os.Mkdir(filepath.Join(branch, "entry"), 0o755))

	captured, err := store.CaptureOverlay(t.Context(), "job", baseline, roots, branch)
	testutil.FailErr(t, "capture overlay", err)

	_, err = workspacebaseline.VerifyDisposal(t.Context(), roots, branch, workspacebaseline.DisposalProof{
		Baseline: baseline,
		Overlay:  captured.Path,
	})
	testutil.FailErr(t, "VerifyDisposal after replacing file with empty folder", err)
}

func TestBranchBaselineSkipsGitlinkFiles(t *testing.T) {
	root := t.TempDir()
	blobs := sourceblob.New(filepath.Join(root, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(root, "manifests"))
	branch := t.TempDir()
	writeFile(t, filepath.Join(branch, "worktree", "main.go"), []byte("package main\n"), 0o644)
	writeFile(t, filepath.Join(branch, "worktree", ".git"), []byte("gitdir: /real/repo/.git/worktrees/wt\n"), 0o644)
	writeFile(t, filepath.Join(branch, "submodule", ".git"), []byte("gitdir: ../.git/modules/submodule\n"), 0o644)

	baseline, err := store.Capture(t.Context(), "gitlink-job", workspacebaseline.Branch(singleRoots(), branch))
	testutil.FailErr(t, "capture baseline", err)

	reader, err := workspacebaseline.Open(t.Context(), baseline, blobs)
	testutil.FailErr(t, "open baseline", err)
	defer func() { _ = reader.Close() }()

	if _, exists, err := reader.Lookup(t.Context(), "worktree/main.go"); err != nil || !exists {
		t.Fatalf("expected worktree/main.go in baseline, exists=%v err=%v", exists, err)
	}
	for _, gitlink := range []string{"worktree/.git", "submodule/.git"} {
		if _, exists, err := reader.Lookup(t.Context(), gitlink); err != nil || exists {
			t.Fatalf("baseline must exclude %s, exists=%v err=%v", gitlink, exists, err)
		}
	}
}

func TestOverlayRebuildsReplacementFolders(t *testing.T) {
	for _, initial := range []string{"file", "link"} {
		for _, shape := range []string{"empty", "child", "restricted"} {
			t.Run(initial+"/"+shape, func(t *testing.T) {
				ctx := t.Context()
				branch := t.TempDir()
				dst := filepath.Join(branch, "item")
				if initial == "file" {
					writeFile(t, dst, []byte("was a file"), 0644)
				} else {
					testutil.FailErr(t, "seed link", os.Symlink("target", dst))
				}
				root := t.TempDir()
				store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "manifests"))
				baseline, err := store.Capture(ctx, "worker", workspacebaseline.Branch(singleRoots(), branch))
				testutil.FailErr(t, "baseline", err)
				testutil.FailErr(t, "remove old entry", os.Remove(dst))
				testutil.FailErr(t, "create folder", os.Mkdir(dst, 0755))
				count := 1
				if shape != "empty" {
					writeFile(t, filepath.Join(dst, "child"), []byte("child"), 0644)
					count++
				}
				mode := os.FileMode(0755)
				if shape == "restricted" {
					mode = 0500
				}
				testutil.FailErr(t, "set mode", os.Chmod(dst, mode))
				defer func() { _ = os.Chmod(dst, 0700) }()
				reader, err := workspacebaseline.Open(ctx, baseline, workspacebaseline.ContentStore(baseline))
				testutil.FailErr(t, "open baseline", err)
				defer func() { _ = reader.Close() }()
				review := func(path string) {
					t.Helper()
					list, err := reader.ChangeSet(ctx, singleRoots(), path)
					testutil.FailErr(t, "inspect", err)
					if len(list) != count || list[0].Path != "item" || list[0].Kind != workspacebaseline.ChangeModified || list[0].FileType != os.ModeDir {
						t.Errorf("changes: %+v", list)
					}
					comparison, err := reader.ComparePath(ctx, singleRoots(), path, "item")
					testutil.FailErr(t, "review", err)
					if comparison.Kind != workspacebaseline.ChangeModified || comparison.Absent || comparison.HasAfter || comparison.HasBefore != (initial == "file") {
						t.Errorf("review: %+v", comparison)
					}
				}
				review(branch)
				capture, err := store.CaptureOverlay(ctx, "worker", baseline, singleRoots(), branch)
				testutil.FailErr(t, "capture", err)
				if capture.Deleted != 0 || capture.Changed != count {
					t.Errorf("capture: %+v", capture)
				}
				rebuilt := t.TempDir()
				_, err = workspacebaseline.Materialize(ctx, baseline, capture.Path, workspacebaseline.ContentStore(baseline), singleRoots(), rebuilt, nil)
				testutil.FailErr(t, "rebuild", err)
				restored := filepath.Join(rebuilt, "item")
				info, err := os.Lstat(restored)
				testutil.FailErr(t, "restored folder", err)
				if !info.IsDir() || info.Mode().Perm() != mode {
					t.Fatalf("restored %v", info.Mode())
				}
				defer func() { _ = os.Chmod(restored, 0700) }()
				if count > 1 {
					assertBody(t, filepath.Join(restored, "child"), "child")
				}
				review(rebuilt)
			})
		}
	}
}
