package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	abs, err := filepath.Abs(strings.TrimSpace(path))
	if err != nil {
		return "", err
	}
	if canonical := fspath.CanonicalPath(abs); canonical != "" {
		return canonical, nil
	}
	return abs, nil
}

// ErrFolderUnknown means that a root cannot be resolved and may be any folder.
var ErrFolderUnknown = errors.New("a project root cannot be resolved")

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

// RootMayBeAttached is RootAttached for a caller that keeps what a folder holds
// while an unresolved root may be that folder.
func RootMayBeAttached(ctx context.Context, projects ProjectLister, path string) (bool, error) {
	attached, err := RootAttached(ctx, projects, path)
	if errors.Is(err, ErrFolderUnknown) {
		slog.WarnContext(ctx, "folder counts as attached: a project root cannot be resolved", "path", path, "err", err)
		return true, nil
	}
	return attached, err
}

// HasPath reports whether one of projects stores path itself as a root.
func HasPath(projects []Project, path string) bool {
	path = filepath.Clean(strings.TrimSpace(path))
	return slices.ContainsFunc(projects, func(p Project) bool {
		return slices.ContainsFunc(p.Roots, func(root Root) bool {
			stored := strings.TrimSpace(root.Path)
			return stored != "" && filepath.Clean(stored) == path
		})
	})
}

// HasFolder reports whether one of projects has the folder at path as a root,
// however links spell either. A path that is denied may name any folder, so
// without a match elsewhere the answer is ErrFolderUnknown.
func HasFolder(projects []Project, path string) (bool, error) {
	if HasPath(projects, path) {
		return true, nil
	}
	want, resolved := fspath.CanonicalPathOrMissing(filepath.Clean(strings.TrimSpace(path)))
	var unknown string
	for i := range projects {
		for _, root := range projects[i].Roots {
			stored := strings.TrimSpace(root.Path)
			if stored == "" {
				continue
			}
			folder, ok := fspath.CanonicalPathOrMissing(filepath.Clean(stored))
			switch {
			case !ok:
				unknown = stored
			case !resolved:
				unknown = path
			case folder == want:
				return true, nil
			}
		}
	}
	if unknown != "" {
		return false, fmt.Errorf("%w: %s", ErrFolderUnknown, unknown)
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
