package projectpaths

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/tools"
)

// OpenRead opens a resolved file for the agent, through shared when a caller
// holds its root. With BoundPath's openings it is the only way tools read a
// file, so a person's path rules hold however a call came to the file. The
// Portable Python runtime opens files itself and asks through ReviewRead.
func (r Resolved) OpenRead(ctx context.Context, tc tools.ToolContext, shared *fseffect.ReadRoot) (*os.File, error) {
	file, err := OpenSessionFile(ctx, tc, r, shared)
	if err != nil {
		return nil, err
	}
	if err := reviewOpened(file, r.Abs, func(paths ...string) error { return tc.ReviewFileReads(ctx, paths...) }); err != nil {
		return nil, err
	}
	return file, nil
}

// ReviewRead asks about the file at reached, which a program opened as named,
// before the program gets its content.
func ReviewRead(ctx context.Context, tc tools.ToolContext, named, reached string) error {
	return tc.ReviewProgramReads(ctx, openedPaths(named, reached)...)
}

// OpenForHost opens rel under root for the host's own work: to prepare, check or
// record a change that has a review of its own, or to read what it produced. It
// asks nobody, so none of the bytes may reach the agent.
func OpenForHost(root, rel string) (*os.File, error) {
	return fseffect.OpenRead(fseffect.Location{Root: root, Rel: rel})
}

// OpenForHost is the function OpenForHost for a resolved file.
func (r Resolved) OpenForHost() (*os.File, error) {
	return OpenForHost(r.Root.Path, filepath.FromSlash(r.ScopeRel))
}

// OpenFolder opens a folder under root to list it. A name is not a file's
// content, so no path rule is asked.
func OpenFolder(root *fseffect.ReadRoot, rel string) (*os.File, error) {
	dir, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err == nil && !info.IsDir() {
		err = &os.PathError{Op: "read", Path: rel, Err: syscall.ENOTDIR}
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

// reviewOpened asks about an open file before its first byte is read, and
// closes a file it may not read. named is the path that led to it.
func reviewOpened(file *os.File, named string, review func(...string) error) error {
	info, err := file.Stat()
	if err == nil && !info.IsDir() {
		err = review(openedPaths(named, file.Name())...)
	}
	if err != nil {
		_ = file.Close()
	}
	return err
}

// openedPaths are the file reached and, when a link led there, the link: a rule
// may name either. With a parent segment in it the named path tells nothing
// more, because its links apply before that segment does.
func openedPaths(named, reached string) []string {
	reached = fspath.CanonicalPath(reached)
	if !filepath.IsAbs(named) || slices.Contains(strings.Split(filepath.ToSlash(named), "/"), "..") {
		return []string{reached}
	}
	if entry := fspath.EntryPath(named); entry != reached {
		return []string{reached, entry}
	}
	return []string{reached}
}
