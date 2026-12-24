package project

import (
	"context"
	"errors"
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
		key, err := folderKey(path)
		if errors.Is(err, ErrRootUnresolved) {
			// What is kept for this folder stays, so its path is enough to
			// order the callers that name it the same way.
			key, err = filepath.Abs(strings.TrimSpace(path))
		}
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

// ErrRootUnresolved means that a path cannot be followed to the folder it names,
// for example because a folder above it cannot be read.
var ErrRootUnresolved = errors.New("root folder cannot be resolved")

// folderKey names the folder at path, however a link spells it. A missing folder
// keeps its name.
func folderKey(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", ErrInvalidPath
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	folder, ok := fspath.CanonicalPathOrMissing(abs)
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrRootUnresolved, abs)
	}
	return folder, nil
}

// PathAttached reports whether some project has a root stored at exactly path.
// It decides for what the host keeps by path: watches, catalogs and snapshots.
func PathAttached(projects []Project, path string) bool {
	path = filepath.Clean(strings.TrimSpace(path))
	for i := range projects {
		for _, root := range projects[i].Roots {
			if stored := strings.TrimSpace(root.Path); stored != "" && filepath.Clean(stored) == path {
				return true
			}
		}
	}
	return false
}

// RootAttached reports whether some project has the folder at path as a root,
// by whatever path. It decides for what the host keeps by folder: scans and
// checkpoints. ErrRootUnresolved means that this is unknown.
func RootAttached(projects []Project, path string) (bool, error) {
	if PathAttached(projects, path) {
		return true, nil
	}
	want, err := folderKey(path)
	if err != nil {
		return false, err
	}
	folders, err := RootFolders(projects)
	if slices.Contains(folders, want) {
		return true, nil
	}
	return false, err
}

// RootFolders resolves the folder of every root. The error names the roots that
// cannot be resolved; the folders of the others are still returned.
func RootFolders(projects []Project) ([]string, error) {
	var folders []string
	var unresolved error
	for i := range projects {
		for _, root := range projects[i].Roots {
			if strings.TrimSpace(root.Path) == "" {
				continue
			}
			folder, err := folderKey(root.Path)
			if err != nil {
				unresolved = errors.Join(unresolved, err)
				continue
			}
			folders = append(folders, folder)
		}
	}
	return folders, unresolved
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
