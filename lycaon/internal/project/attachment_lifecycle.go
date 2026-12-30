package project

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
)

type attachmentClaim struct {
	paths []string
	trees []fspath.RootMatcher
	done  chan struct{}
}

var attachmentLifecycle = struct {
	sync.Mutex
	held map[*attachmentClaim]bool
}{held: make(map[*attachmentClaim]bool)}

// LockAttachmentPaths serializes registration and release of the same roots.
func LockAttachmentPaths(ctx context.Context, paths ...string) (func(), error) {
	return lockAttachments(ctx, false, paths)
}

// LockAttachmentTrees also excludes registration anywhere inside a tree
// between the last registry read and removal of the tree.
func LockAttachmentTrees(ctx context.Context, paths ...string) (func(), error) {
	return lockAttachments(ctx, true, paths)
}

func (c *attachmentClaim) covers(paths []string) bool {
	for _, name := range c.paths {
		if slices.Contains(paths, name) {
			return true
		}
	}
	for _, tree := range c.trees {
		if tree.Contains(paths...) {
			return true
		}
	}
	return false
}

func lockAttachments(ctx context.Context, trees bool, paths []string) (func(), error) {
	claim := &attachmentClaim{done: make(chan struct{})}
	for _, name := range paths {
		key, err := attachmentKey(name)
		if err != nil {
			return nil, err
		}
		claim.paths = append(claim.paths, key)
		if trees {
			claim.trees = append(claim.trees, fspath.NewRootMatcher(key))
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attachmentLifecycle.Lock()
		var wait chan struct{}
		for held := range attachmentLifecycle.held {
			if held.covers(claim.paths) || claim.covers(held.paths) {
				wait = held.done
				break
			}
		}
		if wait == nil {
			attachmentLifecycle.held[claim] = true
		}
		attachmentLifecycle.Unlock()
		if wait == nil {
			return func() {
				attachmentLifecycle.Lock()
				delete(attachmentLifecycle.held, claim)
				close(claim.done)
				attachmentLifecycle.Unlock()
			}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
}

// attachmentKey names the folder at path for a lock, however a link spells it.
// A path that cannot be resolved keeps its own spelling.
func attachmentKey(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", ErrInvalidPath
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if canonical := fspath.CanonicalPath(abs); canonical != "" {
		return canonical, nil
	}
	return abs, nil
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

// TreeAttached checks all stored roots, including projects that cannot be
// loaded for display while deletion or recovery is incomplete.
func TreeAttached(ctx context.Context, projects ProjectLister, path string) (bool, error) {
	type pathReader interface {
		RootPaths(context.Context) ([]string, error)
	}
	if reader, ok := projects.(pathReader); ok {
		paths, err := reader.RootPaths(ctx)
		if err != nil {
			return false, err
		}
		return treeContainsRoot(path, paths)
	}
	list, err := projects.List(ctx)
	if err != nil {
		return false, err
	}
	return TreeHasRoot(path, list...)
}

func TreeHasRoot(path string, projects ...Project) (bool, error) {
	var paths []string
	for _, p := range projects {
		for _, root := range p.Roots {
			if root.Path != "" {
				paths = append(paths, root.Path)
			}
		}
	}
	return treeContainsRoot(path, paths)
}

func treeContainsRoot(path string, paths []string) (bool, error) {
	tree := fspath.NewRootMatcher(path)
	for _, name := range paths {
		if tree.Contains(name) {
			return true, nil
		}
		canonical, ok := fspath.CanonicalPathOrMissing(name)
		if !ok {
			return false, fmt.Errorf("a project root cannot be resolved: %s", name)
		}
		if tree.Contains(canonical) {
			return true, nil
		}
	}
	return false, nil
}
