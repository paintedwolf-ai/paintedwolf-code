package project

import (
	"context"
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

// attachmentKey names the folder at path, however a link spells it. A path that
// cannot be resolved keeps its own spelling.
func attachmentKey(path string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(path))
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
	want, err := attachmentKey(path)
	if err != nil {
		return false, err
	}
	list, err := projects.List(ctx)
	if err != nil {
		return false, err
	}
	for i := range list {
		for _, root := range list[i].Roots {
			if strings.TrimSpace(root.Path) == "" {
				continue
			}
			key, err := attachmentKey(root.Path)
			if err != nil {
				return false, err
			}
			if key == want {
				return true, nil
			}
		}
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
