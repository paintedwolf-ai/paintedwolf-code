package repochange

import (
	"bytes"
	"crypto/sha256"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
// zero when neither ownFiles nor below lists it. A changed packed-refs can also mean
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

// read returns the state of one file that decides something.
func (s refSurfaces) read(path string, readFile func(string) ([]byte, error)) refFileState {
	raw, err := readFile(path)
	if err != nil {
		return refFileState{}
	}
	if filepath.Base(path) == "packed-refs" {
		return readPackedRefs(raw)
	}
	if s.decides(path) == RefsChanged {
		return refFileState{refs: digestOf(raw)}
	}
	return refFileState{own: digestOf(raw)}
}

// readPackedRefs keeps tags and remote branches apart from the local branches
// in the same file, so a fetch does not look like a moved branch.
func readPackedRefs(raw []byte) refFileState {
	var own, refs []byte
	target := &own
	for line := range bytes.Lines(raw) {
		if bytes.HasPrefix(line, []byte("#")) {
			continue
		}
		// A line that starts with ^ belongs to the ref above it.
		if !bytes.HasPrefix(line, []byte("^")) {
			target = &own
			_, name, _ := strings.Cut(string(line), " ")
			if strings.HasPrefix(name, "refs/tags/") || strings.HasPrefix(name, "refs/remotes/") {
				target = &refs
			}
		}
		*target = append(*target, line...)
	}
	var state refFileState
	if len(own) > 0 {
		state.own = digestOf(own)
	}
	if len(refs) > 0 {
		state.refs = digestOf(refs)
	}
	return state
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

func digestOf(raw []byte) fileDigest {
	return fileDigest{sum: sha256.Sum256(raw), exists: true}
}

// below lists the shared files under one folder that exist now, and those a
// linked checkout may have. follow receives each folder before it is listed, so
// a file that comes later raises an event.
func (s refSurfaces) below(path string, follow func(string)) []string {
	switch {
	case path == s.commonDir:
		follow(path)
		return slices.Concat(s.single(), s.below(s.refs(), follow), s.below(s.checkouts(), follow))
	case s.holdsRefs(path):
		return s.refsBelow(path, follow)
	case path == s.checkouts():
		if !isFolder(path) {
			return nil
		}
		follow(path)
		entries, _ := os.ReadDir(path)
		var files []string
		for _, entry := range entries {
			if entry.IsDir() {
				files = append(files, s.below(filepath.Join(path, entry.Name()), follow)...)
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

func (s refSurfaces) refsBelow(folder string, follow func(string)) []string {
	var files []string
	_ = filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil || entry == nil:
			return nil //nolint:nilerr // WalkDir visitor: what went away meanwhile has no refs.
		case entry.IsDir() && !s.holdsRefs(path):
			return fs.SkipDir
		case entry.IsDir():
			follow(path)
		// Git writes a ref under this name first and never keeps it.
		case s.decides(path) != 0 && !strings.HasSuffix(path, ".lock"):
			files = append(files, path)
		}
		return nil
	})
	return files
}

func pathWithin(folder, path string) bool { return path == folder || pathBeneath(folder, path) }

func pathBeneath(folder, path string) bool {
	rel, err := filepath.Rel(folder, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}
