package project

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/keylock"
)

var attachmentLifecycle keylock.Group

// LockAttachmentPaths serializes new durable bindings and the final
// ownership check/removal of their physical resources at the same path.
func LockAttachmentPaths(ctx context.Context, paths ...string) (func(), error) {
	keys := make([]string, 0, len(paths))
	for _, path := range paths {
		key, err := attachmentKey(path)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var releases []func()
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, key := range slices.Compact(keys) {
		unlock, err := attachmentLifecycle.Acquire(ctx, key)
		if err != nil {
			release()
			return nil, err
		}
		releases = append(releases, unlock)
	}
	return release, nil
}

// attachmentKey names the folder at path for a lock, however a link spells it.
// A path that cannot be resolved keeps its own spelling.
func attachmentKey(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", ErrInvalidPath
	}
	abs, err := absoluteSpelling(path)
	if err != nil {
		return "", err
	}
	if canonical, ok := fspath.CanonicalPathOrMissing(abs); ok {
		return canonical, nil
	}
	return filepath.Clean(abs), nil
}

// ProjectLister reads every registered project.
type ProjectLister interface {
	List(ctx context.Context) ([]Project, error)
}

// RootAttached reports whether some project has the folder at path as a root.
// An error means that this is unknown, not that the root is detached.
func RootAttached(ctx context.Context, projects ProjectLister, path string) (bool, error) {
	list, err := projects.List(ctx)
	if err != nil {
		return false, err
	}
	return HasFolder(list, path)
}

// HasPath reports whether one of projects stores path itself as a root.
func HasPath(projects []Project, path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	path = filepath.Clean(path)
	return slices.ContainsFunc(projects, func(p Project) bool {
		return slices.ContainsFunc(p.Roots, func(root Root) bool {
			return strings.TrimSpace(root.Path) != "" && filepath.Clean(root.Path) == path
		})
	})
}

func hasDotDotSegment(path string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "..")
}

// HasFolder reports whether one of projects has the folder at path as a root,
// however links spell either. A path that is denied may name any folder, so
// without a match elsewhere the answer is an error.
func HasFolder(projects []Project, path string) (bool, error) {
	if strings.TrimSpace(path) == "" {
		return false, nil
	}
	want, resolved := fspath.CanonicalPathOrMissing(path)
	pathHasDotDot := hasDotDotSegment(path)
	var unknown string
	for i := range projects {
		for _, root := range projects[i].Roots {
			if strings.TrimSpace(root.Path) == "" {
				continue
			}
			if !pathHasDotDot && !hasDotDotSegment(root.Path) && filepath.Clean(root.Path) == filepath.Clean(path) {
				return true, nil
			}
			folder, ok := fspath.CanonicalPathOrMissing(root.Path)
			switch {
			case !ok:
				unknown = root.Path
			case !resolved:
				unknown = path
			case folder == want:
				return true, nil
			}
		}
	}
	if unknown != "" {
		return false, fmt.Errorf("a project root cannot be resolved: %s", unknown)
	}
	return false, nil
}

func lockCreationRoots(ctx context.Context, id string, params CreateParams) (func(), error) {
	paths := make([]string, 0, len(params.Roots))
	for _, root := range params.Roots {
		paths = append(paths, root.Path)
	}
	if params.Draft {
		base, err := configdir.UserConfigDir()
		if err != nil {
			return nil, err
		}
		paths = append(paths, enginepaths.DraftWorkspaceUnder(base, id))
	}
	return LockAttachmentPaths(ctx, paths...)
}

// RootHolder reads every stored root while none is added, moved or detached.
type RootHolder interface {
	HoldRoots(ctx context.Context, fn func(paths []string) error) error
}

// TreeAttached reports whether any project has a root at path or inside it, also a
// project whose deletion is incomplete. Asked after the folder was moved away, it
// stays right: no project can find the folder there any more. An error means that
// this is unknown.
func TreeAttached(ctx context.Context, projects RootHolder, path string) (bool, error) {
	var stored []string
	if err := projects.HoldRoots(ctx, func(paths []string) error {
		stored = paths
		return nil
	}); err != nil {
		return false, err
	}
	return treeHoldsRoot(path, stored)
}

// TreeHasRoot reports whether one of roots is at path or inside it, however links
// spell it.
func TreeHasRoot(path string, roots []Root) (bool, error) {
	paths := make([]string, 0, len(roots))
	for _, root := range roots {
		paths = append(paths, root.Path)
	}
	return treeHoldsRoot(path, paths)
}

func treeHoldsRoot(path string, roots []string) (bool, error) {
	tree := fspath.NewRootMatcher(path)
	var unknown string
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		folder, ok := fspath.CanonicalPathOrMissing(root)
		if tree.Contains(root, folder) {
			return true, nil
		}
		if !ok {
			unknown = root
		}
	}
	if unknown != "" {
		return false, fmt.Errorf("a project root cannot be resolved: %s", unknown)
	}
	return false, nil
}
