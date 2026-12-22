package repochange

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
)

// maxAdoptedChanges bounds total inspected entries when a new directory tree
// appears on a per-directory watcher (Linux inotify / kqueue). Past this cap,
// the watcher stops reading and emits a bare resync.
const (
	maxAdoptedChanges = 512
	adoptReadChunk    = 64
)

type adoptedBoundaryDir struct{ abs, rel string }

func (w *worktreeWatcher) adoptCreatedTreeWithBoundaries(absDir, relDir string) ([]WorktreeChange, []adoptedBoundaryDir) {
	changes, _, boundaries := w.adoptCreatedTreeInternal(absDir, relDir)
	return changes, boundaries
}

func (w *worktreeWatcher) adoptCreatedTreeInternal(absDir, relDir string) ([]WorktreeChange, int, []adoptedBoundaryDir) {
	rootHandle, err := os.OpenRoot(fspath.DirectoryRootPath(w.root))
	if err != nil {
		return []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, 0, nil
	}
	defer func() { _ = rootHandle.Close() }()

	type dirItem struct{ abs, rel string }
	queue := []dirItem{{abs: absDir, rel: relDir}}
	changes := []WorktreeChange{{Path: relDir, Kind: WorktreeChangeStructural}}
	var boundaries []adoptedBoundaryDir
	inspected := 0
	needsResync := false

	for len(queue) > 0 && !needsResync {
		cur := queue[0]
		queue = queue[1:]

		if w.addMeasuredDir(cur.abs) != addRegistered {
			w.noteUnwatchedDir()
			needsResync = true
			break
		}
		// Open through rootHandle strictly after inotify_add_watch so path
		// traversal stays root-confined and concurrent writes either appear
		// here or trigger a subsequent kernel event.
		dirFile, openErr := rootHandle.OpenFile(filepath.FromSlash(cur.rel), fspath.DirectoryOpenFlags, 0)
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				continue
			}
			needsResync = true
			break
		}
		for !needsResync {
			entries, readErr := dirFile.ReadDir(adoptReadChunk)
			for _, entry := range entries {
				inspected++
				if inspected > maxAdoptedChanges {
					needsResync = true
					break
				}
				name := entry.Name()
				childAbs := filepath.Join(cur.abs, name)
				childRel := cur.rel + "/" + name
				if privateCredentialWatch(w.root, childRel) {
					continue
				}
				if entry.IsDir() && recoveryOnlyNotice(w.root, childRel) {
					// Keep the catalog exclusion. A moved-in recovery-only
					// container still needs a credential watch for later siblings.
					if w.isCredentialRegistered() && !isGitMetadataPath(childRel) &&
						(w.scope == nil || !w.scope.InControlPlane(childRel)) {
						boundaries = append(boundaries, adoptedBoundaryDir{abs: childAbs, rel: childRel})
					}
					continue
				}
				if w.scope != nil && w.scope.BoundaryPath(childRel, false) != "" {
					continue
				}
				changes = append(changes, WorktreeChange{Path: childRel, Kind: WorktreeChangeStructural})
				// DirEntry.IsDir is false for symlinks to directories, keeping
				// symlinked subtrees outside the watched geometry.
				if entry.IsDir() {
					if w.scope == nil || w.scope.BoundaryDir(childRel) == "" {
						queue = append(queue, dirItem{abs: childAbs, rel: childRel})
					} else if !isGitMetadataPath(childRel) && !w.scope.InControlPlane(childRel) {
						boundaries = append(boundaries, adoptedBoundaryDir{abs: childAbs, rel: childRel})
					}
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				needsResync = true
				break
			}
		}
		_ = dirFile.Close()
	}

	if needsResync {
		return []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, inspected, boundaries
	}
	return changes, inspected, boundaries
}
