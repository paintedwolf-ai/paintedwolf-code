package repochange

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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

// read returns the state of one file that decides something, empty with every
// error. Only an absent error says that the file is not there.
func (s refSurfaces) read(path string, readFile func(string) ([]byte, error)) (refFileState, error) {
	raw, err := readFile(path)
	switch {
	case err != nil:
		return refFileState{}, err
	case filepath.Base(path) == "packed-refs":
		return readPackedRefs(raw), nil
	case s.decides(path) == RefsChanged:
		return refFileState{refs: digestOf(raw)}, nil
	}
	return refFileState{own: digestOf(raw)}, nil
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

// refName returns the Git ref name (such as "refs/heads/main") for a loose ref
// file under heads, tags, or remotes.
func (s refSurfaces) refName(path string) (string, bool) {
	if !pathBeneath(s.heads(), path) && !pathBeneath(s.tags(), path) && !pathBeneath(s.remotes(), path) {
		return "", false
	}
	rel, err := filepath.Rel(s.commonDir, path)
	if err != nil {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func (s refSurfaces) packedRefs() string { return filepath.Join(s.commonDir, "packed-refs") }

func refKindForName(name string) Kind {
	if strings.HasPrefix(name, "refs/tags/") || strings.HasPrefix(name, "refs/remotes/") {
		return RefsChanged
	}
	return HeadMoved
}

// parsePackedRefs returns the ref name -> target OID mapping from packed-refs.
func parsePackedRefs(raw []byte) map[string]string {
	out := map[string]string{}
	for line := range bytes.Lines(raw) {
		if bytes.HasPrefix(line, []byte("#")) || bytes.HasPrefix(line, []byte("^")) {
			continue
		}
		trimmed := strings.TrimSpace(string(line))
		oid, name, ok := strings.Cut(trimmed, " ")
		if !ok || oid == "" || name == "" {
			continue
		}
		out[name] = oid
	}
	return out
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
