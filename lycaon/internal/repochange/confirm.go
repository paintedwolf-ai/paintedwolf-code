package repochange

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Evidence records what a stored answer was read from: every folder listed and
// every file opened under one root, as each was just before its read. Confirm
// alone decides whether the answer is still current. Events only bring work
// forward: a platform can lose them, and a store through a mapping sends none.
type Evidence struct {
	mu    sync.RWMutex
	paths map[string]evidencePath
}

type evidencePath struct {
	seen fspath.FileObservation
	// settled is false when a later change could leave seen as it is. Such a
	// path never confirms.
	settled bool
	folder  bool
}

// ReadFolder records an open folder that is about to be listed. rel is
// relative to the root, with slashes.
func (e *Evidence) ReadFolder(rel string, folder *os.File) error {
	floor := fspath.FolderChangeFloor(folder)
	info, err := folder.Stat()
	if err != nil {
		return err
	}
	e.record(rel, info, floor, true)
	return nil
}

// ReadFile records a file whose bytes are about to be read. floor was taken
// before info. Recorded first, a comparison during the read sees either what
// the read used or no record of a file that is still to be read.
func (e *Evidence) ReadFile(rel string, info fs.FileInfo, floor fspath.ChangeFloor) {
	e.record(rel, info, floor, false)
}

func (e *Evidence) record(rel string, info fs.FileInfo, floor fspath.ChangeFloor, folder bool) {
	seen := fspath.ObserveFile(info)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.paths == nil {
		e.paths = make(map[string]evidencePath)
	}
	e.paths[rel] = evidencePath{seen: seen, settled: floor.Settles(seen), folder: folder}
}

// Has reports whether rel was read.
func (e *Evidence) Has(rel string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	_, ok := e.paths[rel]
	return ok
}

// HasFolder reports whether rel was listed.
func (e *Evidence) HasFolder(rel string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.paths[rel].folder
}

// Len returns the number of paths recorded.
func (e *Evidence) Len() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.paths)
}

// Reset drops all evidence before the whole root is read again.
func (e *Evidence) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	clear(e.paths)
}

// Forget drops rel and everything beneath it.
func (e *Evidence) Forget(rel string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.paths, rel)
	for path := range e.paths {
		if ChildBeneath(rel, path) != "" {
			delete(e.paths, path)
		}
	}
}

// KeepChildren drops what lies beneath folder, except under the direct
// children that keep admits.
func (e *Evidence) KeepChildren(folder string, keep func(child string) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for path := range e.paths {
		if child := ChildBeneath(folder, path); child != "" && !keep(child) {
			delete(e.paths, path)
		}
	}
}

// Confirm compares the evidence with root on disk and returns the paths that
// no longer support the answer, in order. None means that the answer was
// current when Confirm ran.
func (e *Evidence) Confirm(ctx context.Context, root string) ([]string, error) {
	return e.compare(ctx, root, true)
}

// Moved returns the paths that visibly differ from the disk. It is for a caller
// that knows every read began after the request: a path read too soon after its
// last change to prove it unchanged since then was still read in time.
func (e *Evidence) Moved(ctx context.Context, root string) ([]string, error) {
	return e.compare(ctx, root, false)
}

func (e *Evidence) compare(ctx context.Context, root string, proven bool) ([]string, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var changed []string
	checked := 0
	for rel, path := range e.paths {
		if checked%256 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		checked++
		if path.settled || !proven {
			info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
			if err == nil && fspath.ObserveFile(info) == path.seen {
				continue
			}
		}
		changed = append(changed, rel)
	}
	slices.Sort(changed)
	return changed, nil
}

// ChildBeneath returns the direct child of folder that path is or lies under,
// or "" when path is not beneath folder. Both are root-relative with slashes.
func ChildBeneath(folder, path string) string {
	if path == "." {
		return ""
	}
	prefix := ""
	if folder != "." {
		prefix = folder + "/"
	}
	rest, beneath := strings.CutPrefix(path, prefix)
	if !beneath {
		return ""
	}
	name, _, _ := strings.Cut(rest, "/")
	return prefix + name
}
