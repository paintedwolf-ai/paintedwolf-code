//go:build darwin || linux

package recovery_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// A worker sees all of the project's history, of which only what it builds on is copied.
func TestMountedWorkerBorrowsTheProjectsHistory(t *testing.T) {
	testutil.SkipIfShort(t, "requires a kernel mount")
	names := map[string]string{"topic": "on the branch", "v1": "under the tag", "origin/elsewhere": "on the remote branch"}
	commits := map[string]string{}
	var objects string
	_, mgr, view, _ := mountedProject(t, privategit.ManagerConfig{}, func(trunk string) {
		objects = filepath.Join(trunk, ".git", "objects")
		for name, message := range names {
			commits[name] = git(t, trunk, "commit-tree", "-p", "HEAD", "-m", message, "HEAD^{tree}")
		}
		gittest.Run(t, trunk, "branch", "topic", commits["topic"])
		gittest.Run(t, trunk, "gc")
		gittest.Run(t, trunk, "tag", "v1", commits["v1"])
		gittest.Run(t, trunk, "update-ref", "refs/remotes/origin/elsewhere", commits["origin/elsewhere"])
	})
	dir := view.PrimaryWorkPath
	before := folderNames(t, objects)
	for name, message := range names {
		if got := git(t, dir, "log", "-1", "--format=%s", name); got != message {
			t.Errorf("%s: %q, want %q", name, got, message)
		}
	}
	gittest.Run(t, dir, "fsck", "--full")

	shown := filepath.Join(dir, ".git", "project-objects", "0")
	if err := os.WriteFile(filepath.Join(shown, "pack", "written"), nil, 0o600); err == nil {
		t.Error("the project's objects can be written through the worker's folder")
	}
	if err := os.Mkdir(filepath.Join(shown, "made"), 0o700); err == nil {
		t.Error("a folder can be made among the project's objects")
	}
	head := git(t, dir, "rev-parse", "HEAD")
	if err := os.RemoveAll(filepath.Join(shown, head[:2])); err == nil {
		if _, err := os.Lstat(filepath.Join(shown, "pack")); err != nil {
			t.Errorf("the project's objects are gone from the worker's folder: %v", err)
		}
	}
	if after := folderNames(t, objects); after != before {
		t.Errorf("the project's objects changed from %s to %s", before, after)
	}
	lenders, err := os.ReadFile(filepath.Join(dir, ".git", "objects", "info", "alternates"))
	testutil.FailErr(t, "read what the repository borrows from", err)
	if strings.Contains(string(lenders), objects) || !strings.Contains(string(lenders), shown) {
		t.Errorf("the repository borrows from outside the worker's folder:\n%s", lenders)
	}
	entries, err := os.ReadDir(filepath.Join(dir, ".git"))
	testutil.FailErr(t, "list .git", err)
	for _, entry := range entries {
		if entry.Name() == "project-objects" {
			t.Error("a walk through the worker's folder reads the project's objects")
		}
	}

	writeFile(t, filepath.Join(dir, "work"), "work\n")
	gittest.Run(t, dir, "add", "work")
	gittest.Run(t, dir, "commit", "-m", "work")
	work := git(t, dir, "rev-parse", "HEAD")
	saved, err := mgr.CaptureCheckpointGitState(t.Context(), view.ViewID, "checkpoint")
	testutil.FailErr(t, "checkpoint", err)
	if !mgr.Store().HasObject(work) || !mgr.Store().HasObject(head) {
		t.Error("the worker's commit or what it is built on is not kept")
	}
	for name, commit := range commits {
		if mgr.Store().HasObject(commit) {
			t.Errorf("%s was copied", name)
		}
	}
	if len(saved.Refs) != 1 || len(saved.Tags) != 0 {
		t.Errorf("the checkpoint holds the project's own refs: %v %v", saved.Refs, saved.Tags)
	}

	// A worker may remove all it finds in .git, which reaches nothing of the project.
	for _, entry := range entries {
		testutil.FailErr(t, "remove "+entry.Name(), os.RemoveAll(filepath.Join(dir, ".git", entry.Name())))
	}
	if after := folderNames(t, objects); after != before {
		t.Errorf("removing .git changed the project's objects from %s to %s", before, after)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(gittest.Run(t, dir, args...))
}

func folderNames(t *testing.T, dir string) string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		names = append(names, strings.TrimPrefix(path, dir))
		return err
	})
	testutil.FailErr(t, "list "+dir, err)
	return strings.Join(names, " ")
}
