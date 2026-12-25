package repochange

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/gitrepo"
)

// linkedCheckoutFiles are the files of a linked checkout's administrative
// folder that say where it is and what it has checked out.
var linkedCheckoutFiles = []string{"gitdir", "commondir", "HEAD", "locked"}

// refSurfaces names the git files whose content decides HeadMoved, RefsChanged
// and IndexChanged for one checkout. The index and the logs are the checkout's
// own; all checkouts of the repository share the rest.
type refSurfaces struct {
	gitDir    string
	commonDir string
}

func (s refSurfaces) index() string { return filepath.Join(s.gitDir, "index") }

// commondir is the file that leads a linked checkout to its repository.
func (s refSurfaces) commondir() string { return filepath.Join(s.gitDir, "commondir") }

// single lists the shared files outside any folder of refs or checkouts.
func (s refSurfaces) single() []string {
	return []string{filepath.Join(s.commonDir, "HEAD"), filepath.Join(s.commonDir, "packed-refs")}
}

// own reports whether path is the checkout's own index or one of its logs.
func (s refSurfaces) own(path string) bool { return path == s.index() || pathBeneath(s.logs(), path) }

func (s refSurfaces) refs() string      { return filepath.Join(s.commonDir, "refs") }
func (s refSurfaces) heads() string     { return filepath.Join(s.refs(), "heads") }
func (s refSurfaces) tags() string      { return filepath.Join(s.refs(), "tags") }
func (s refSurfaces) remotes() string   { return filepath.Join(s.refs(), "remotes") }
func (s refSurfaces) logs() string      { return filepath.Join(s.gitDir, "logs") }
func (s refSurfaces) checkouts() string { return filepath.Join(s.commonDir, "worktrees") }

// refFolders hold one file for each ref that is not packed.
func (s refSurfaces) refFolders() []string { return []string{s.heads(), s.tags(), s.remotes()} }

// repeatsRefs reports a log that only repeats what its tag or remote branch says.
func (s refSurfaces) repeatsRefs(path string) bool {
	logs := filepath.Join(s.logs(), "refs")
	return pathWithin(filepath.Join(logs, "tags"), path) || pathWithin(filepath.Join(logs, "remotes"), path)
}

// decides returns what a change of path, once it exists as a file, means, or
// zero when neither below nor logsBelow lists it. A changed packed-refs can also mean
// RefsChanged alone, which its content tells.
func (s refSurfaces) decides(path string) Kind {
	switch {
	case path == s.index():
		return IndexChanged
	case pathBeneath(s.tags(), path), pathBeneath(s.remotes(), path):
		return RefsChanged
	case s.repeatsRefs(path):
		return 0
	case slices.Contains(s.single(), path), pathBeneath(s.heads(), path), pathBeneath(s.logs(), path):
		return HeadMoved
	case filepath.Dir(filepath.Dir(path)) == s.checkouts() && slices.Contains(linkedCheckoutFiles, filepath.Base(path)):
		return HeadMoved
	}
	return 0
}

// holdsRefs reports whether path is a folder of refs, or the one above them.
func (s refSurfaces) holdsRefs(path string) bool {
	return path == s.refs() ||
		slices.ContainsFunc(s.refFolders(), func(folder string) bool { return pathWithin(folder, path) })
}

// holdsFiles reports whether path is or may be a folder of shared files.
func (s refSurfaces) holdsFiles(path string) bool {
	return path == s.checkouts() || filepath.Dir(path) == s.checkouts() || s.holdsRefs(path)
}

// mayHoldFiles reports whether a file that decides something could give way to a
// folder of such files.
func (s refSurfaces) mayHoldFiles(path string) bool {
	return s.holdsRefs(path) || pathBeneath(s.logs(), path)
}

// maxHashedRefFile bounds what one event reads; a larger index counts as
// changed when its size or time does.
const maxHashedRefFile = 256 << 20

// openRefFile opens a Git metadata file through gitrepo.File so pipes, devices,
// and directories are refused without blocking.
func openRefFile(path string) (*os.File, error) { return gitrepo.File(path).Open() }

// read returns the state of one file that decides something, empty with every
// error. Only an absent error says that the file is not there.
func (s refSurfaces) read(path string, openFile func(string) (*os.File, error)) (refFileState, error) {
	file, err := openFile(path)
	if err != nil {
		return refFileState{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return refFileState{}, err
	}
	if info.Size() > maxHashedRefFile {
		digest := digestSizeAndTime(info)
		if s.decides(path) == RefsChanged {
			return refFileState{refs: digest}, nil
		}
		return refFileState{own: digest}, nil
	}
	limited := io.LimitReader(file, maxHashedRefFile)
	if filepath.Base(path) == "packed-refs" {
		return readPackedRefs(limited)
	}
	digest, err := digestStream(limited)
	if err != nil {
		return refFileState{}, err
	}
	if s.decides(path) == RefsChanged {
		return refFileState{refs: digest}, nil
	}
	return refFileState{own: digest}, nil
}

func digestSizeAndTime(info fs.FileInfo) fileDigest {
	sum := sha256.New()
	fmt.Fprintf(sum, "%d %d", info.Size(), info.ModTime().UnixNano())
	return fileDigest{sum: [sha256.Size]byte(sum.Sum(nil)), exists: true}
}

func digestStream(r io.Reader) (fileDigest, error) {
	sum := sha256.New()
	if _, err := io.Copy(sum, r); err != nil {
		return fileDigest{}, err
	}
	return fileDigest{sum: [sha256.Size]byte(sum.Sum(nil)), exists: true}, nil
}

// absent reports an error that proves nothing of the wanted kind is at a path.
// Branch a may take the place of branch a/b, and the other way around.
func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EISDIR)
}

// isFolder reports whether a folder is, or may be, at path.
func isFolder(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return !absent(err)
	}
	return info.IsDir()
}

// readPackedRefs keeps tags and remote branches apart from the local branches
// in the same file, so a fetch does not look like a moved branch.
func readPackedRefs(r io.Reader) (refFileState, error) {
	ownSum, refsSum := sha256.New(), sha256.New()
	var hasOwn, hasRefs bool
	toRefs := false
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 && !bytes.HasPrefix(line, []byte("#")) {
			// A line that starts with ^ belongs to the ref above it.
			if !bytes.HasPrefix(line, []byte("^")) {
				_, name, _ := strings.Cut(string(line), " ")
				toRefs = strings.HasPrefix(name, "refs/tags/") || strings.HasPrefix(name, "refs/remotes/")
			}
			if toRefs {
				_, _ = refsSum.Write(line)
				hasRefs = true
			} else {
				_, _ = ownSum.Write(line)
				hasOwn = true
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return refFileState{}, err
		}
	}
	var state refFileState
	if hasOwn {
		state.own = fileDigest{sum: [sha256.Size]byte(ownSum.Sum(nil)), exists: true}
	}
	if hasRefs {
		state.refs = fileDigest{sum: [sha256.Size]byte(refsSum.Sum(nil)), exists: true}
	}
	return state, nil
}

// refFileState is the content one file had. refs is set for what tags and remote
// branches say, own for everything else.
type refFileState struct {
	own, refs fileDigest
}

type fileDigest struct {
	sum    [sha256.Size]byte
	exists bool
}

// below lists the shared files under one folder that exist now, and those a
// linked checkout may have. follow receives each folder before list reads it, so
// a file that comes later raises an event.
func (s refSurfaces) below(path string, follow func(string), list func(string) ([]fs.DirEntry, bool)) []string {
	switch {
	case path == s.commonDir:
		follow(path)
		return slices.Concat(s.single(), s.below(s.refs(), follow, list), s.below(s.checkouts(), follow, list))
	case s.holdsRefs(path):
		return s.refsBelow(path, follow, list)
	case path == s.checkouts():
		if !isFolder(path) {
			return nil
		}
		follow(path)
		var files []string
		entries, _ := list(path)
		for _, entry := range entries {
			if entry.IsDir() {
				files = append(files, s.below(filepath.Join(path, entry.Name()), follow, list)...)
			}
		}
		return files
	case filepath.Dir(path) == s.checkouts():
		if !isFolder(path) {
			return nil
		}
		follow(path)
		var files []string
		for _, name := range linkedCheckoutFiles {
			files = append(files, filepath.Join(path, name))
		}
		return files
	}
	return nil
}

func (s refSurfaces) refsBelow(path string, follow func(string), list func(string) ([]fs.DirEntry, bool)) []string {
	if !isFolder(path) {
		return s.refAt(path)
	}
	follow(path)
	entries, folder := list(path)
	if !folder {
		return s.refAt(path)
	}
	var files []string
	for _, entry := range entries {
		child := filepath.Join(path, entry.Name())
		switch {
		case !entry.IsDir():
			files = append(files, s.refAt(child)...)
		case s.holdsRefs(child):
			files = append(files, s.refsBelow(child, follow, list)...)
		}
	}
	return files
}

// refAt returns path if a file there is a ref. Git writes a ref under a name with
// .lock first and never keeps it.
func (s refSurfaces) refAt(path string) []string {
	if s.decides(path) == 0 || strings.HasSuffix(path, ".lock") {
		return nil
	}
	return []string{path}
}

// logsBelow lists the logs under one folder that say more than their ref.
// follow receives each folder before list reads it, so a file that comes later
// raises an event.
func (s refSurfaces) logsBelow(folder string, follow func(string), list func(string) ([]fs.DirEntry, bool)) []string {
	if isFolder(folder) {
		follow(folder)
	}
	entries, dir := list(folder)
	if !dir {
		return []string{folder}
	}
	var files []string
	for _, entry := range entries {
		path := filepath.Join(folder, entry.Name())
		switch {
		case s.repeatsRefs(path):
		case entry.IsDir():
			files = append(files, s.logsBelow(path, follow, list)...)
		default:
			files = append(files, path)
		}
	}
	return files
}

func pathWithin(folder, path string) bool { return path == folder || pathBeneath(folder, path) }

func pathBeneath(folder, path string) bool {
	rel, err := filepath.Rel(folder, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}
