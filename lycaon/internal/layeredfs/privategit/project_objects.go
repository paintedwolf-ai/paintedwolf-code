package privategit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// A project can have more objects than could be copied or listed while a worker waits. So a mounted view's
// repository borrows them. Its worker reaches the project only through the mount, which shows each of the
// project's object folders, for reading, as a numbered folder in projectObjectsName of the private .git.
// What the worker builds on is copied into the store, because the project may drop it.
//
// Listings of .git leave the name out, so nothing that walks the worker's folder reads the project's objects.
const projectObjectsName = "project-objects"

// inProjectObjects reports a path in a private .git that shows the project's objects.
func inProjectObjects(subRel string) bool {
	return subRel == projectObjectsName || strings.HasPrefix(subRel, projectObjectsName+"/")
}

// requireWholeHistory refuses a shallow clone, and a partial clone with missing objects, before the worker
// commits anything: no checkpoint could hold commits whose history is not there.
func requireWholeHistory(ctx context.Context, storeObjectsDir string, project []authorizedObjectDir, start repoStartState) error {
	var promisorDir string
	for _, dir := range project {
		_, err := os.Lstat(filepath.Join(filepath.Dir(dir.path), "shallow"))
		if err == nil {
			return fmt.Errorf("%w: %s is a shallow clone", ErrCorruptObjectStore, filepath.Dir(dir.path))
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		packs, err := os.ReadDir(filepath.Join(dir.path, "pack"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if promisorDir == "" && slices.ContainsFunc(packs, func(pack fs.DirEntry) bool { return strings.HasSuffix(pack.Name(), ".promisor") }) {
			promisorDir = filepath.Dir(dir.path)
		}
	}
	if promisorDir == "" {
		return nil
	}
	var projectDirs []string
	for _, dir := range project {
		root, err := openAuthorizedObjectRoot(dir)
		if err != nil {
			return err
		}
		_ = root.Close()
		projectDirs = append(projectDirs, dir.path)
	}
	var stdinBuf bytes.Buffer
	seen := make(map[string]struct{}, len(start.tips)+len(start.refs))
	addTip := func(raw string) {
		oid := strings.ToLower(strings.TrimSpace(raw))
		if len(oid) == 40 && isHexString(oid) {
			if _, ok := seen[oid]; !ok {
				seen[oid] = struct{}{}
				stdinBuf.WriteString(oid)
				stdinBuf.WriteByte('\n')
			}
		}
	}
	for _, tip := range start.tips {
		addTip(tip)
	}
	for _, oid := range start.refs {
		addTip(oid)
	}
	if stdinBuf.Len() == 0 {
		return nil
	}
	check, err := newCheckRepoIn(filepath.Dir(storeObjectsDir), projectDirs...)
	if err != nil {
		return err
	}
	defer check.close()
	if err := check.run(ctx, []string{"rev-list", "--objects", "--no-object-names", "--missing=error", "--stdin"}, gitexec.Opts{Input: stdinBuf.Bytes()}, io.Discard); err != nil {
		if errors.Is(err, CauseCheckFailed) {
			return fmt.Errorf("%w: %s is a partial clone with missing objects: %w", ErrCorruptObjectStore, promisorDir, err)
		}
		return err
	}
	return nil
}

// openBehind opens the project's folder that subRel lies in, and gives the path there. Only the folders
// that the host authorized when it prepared the repository are open.
func openBehind(dirs []authorizedObjectDir, subRel string) (*os.Root, string, error) {
	number, rel, _ := strings.Cut(strings.TrimPrefix(subRel, projectObjectsName+"/"), "/")
	index, err := strconv.Atoi(number)
	if err != nil || index < 0 || index >= len(dirs) || strconv.Itoa(index) != number {
		return nil, "", fs.ErrNotExist
	}
	// Each folder that the project itself borrows from has its own number.
	if path.Clean(rel) == "info/alternates" {
		return nil, "", fs.ErrNotExist
	}
	root, err := openAuthorizedObjectRoot(dirs[index])
	if errors.Is(err, ErrUnauthorizedGitTarget) {
		err = fs.ErrNotExist
	}
	return root, path.Clean(rel), err
}

// refuseProjectObjects keeps the project's objects read-only.
func refuseProjectObjects(subRel string, writeIntent bool) error {
	if writeIntent && inProjectObjects(subRel) {
		return syscall.EROFS
	}
	return nil
}

// alternatesOf are the object folders that the Git of a view's repository borrows from.
func (view *managedView) alternatesOf(store *RetainedObjectStore, repoRel string, project []authorizedObjectDir) []string {
	dirs := []string{store.ObjectsDir()}
	for i, dir := range project {
		shown := dir.path
		if view.kernelMounted {
			shown = filepath.Join(view.worktreeOf(repoRel), ".git", projectObjectsName, strconv.Itoa(i))
		}
		dirs = append(dirs, shown)
	}
	return dirs
}

// borrowProject has an existing repository of a mounted view borrow from the project as it is now.
// Without a project repository the store alone has to do, which the check of the worker's own tips tells.
func (view *managedView) borrowProject(mgr *Manager, repoRel string, opened *openedRepo) ([]authorizedObjectDir, error) {
	if view.materialized {
		return nil, nil
	}
	layout, err := resolveSourceRepoLayout(view.trunkDir, repoRel, view.authorizedGitDirs, forbiddenTargetDirs(mgr, view.viewID))
	if err != nil {
		return nil, nil
	}
	if err := opened.root.MkdirAll(projectObjectsName, 0o755); err != nil {
		return nil, err
	}
	return layout.authorizedObjects, opened.borrowFrom(view.alternatesOf(mgr.store, repoRel, layout.authorizedObjects)...)
}

func (view *managedView) projectObjects(repoRel string) []authorizedObjectDir {
	view.mu.Lock()
	defer view.mu.Unlock()
	if repo := view.repos[repoRel]; repo != nil {
		return repo.projectObjects
	}
	return nil
}

// allProjectObjects are those behind every repository of the view: a repository that the worker cloned from
// one of them borrows the same way.
func (view *managedView) allProjectObjects() []authorizedObjectDir {
	view.mu.Lock()
	defer view.mu.Unlock()
	var dirs []authorizedObjectDir
	for _, repo := range view.repos {
		if repo != nil {
			dirs = append(dirs, repo.projectObjects...)
		}
	}
	return dirs
}

// presentObjectDirs are the folders that still are what was authorized.
func presentObjectDirs(dirs []authorizedObjectDir) []string {
	var present []string
	for _, dir := range dirs {
		root, err := openAuthorizedObjectRoot(dir)
		if err != nil {
			continue
		}
		_ = root.Close()
		present = append(present, dir.path)
	}
	return present
}
