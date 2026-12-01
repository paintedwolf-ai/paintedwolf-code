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
		abs, err := filepath.Abs(strings.TrimSpace(path))
		if err != nil {
			return nil, err
		}
		keys = append(keys, fspath.CanonicalPath(abs))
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
