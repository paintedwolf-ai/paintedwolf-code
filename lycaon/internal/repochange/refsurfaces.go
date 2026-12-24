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
// and IndexChanged for one checkout.
type refSurfaces struct {
	gitDir    string
	commonDir string
}

func (s refSurfaces) index() string { return filepath.Join(s.gitDir, "index") }

// single lists the files outside any folder of refs, logs or checkouts.
func (s refSurfaces) single() []string {
	return []string{
		filepath.Join(s.gitDir, "HEAD"),
		filepath.Join(s.gitDir, "packed-refs"),
		filepath.Join(s.commonDir, "HEAD"),
		filepath.Join(s.commonDir, "packed-refs"),
	}
}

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
// zero when files does not list it. A changed packed-refs can also mean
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

// holdsFiles reports whether path is or may be a folder that holds such files.
func (s refSurfaces) holdsFiles(path string) bool {
	return path == s.checkouts() || filepath.Dir(path) == s.checkouts() ||
		slices.ContainsFunc(s.refFolders(), func(folder string) bool { return pathWithin(folder, path) })
}

// read returns the state of one file that decides something.
func (s refSurfaces) read(path string) refFileState {
	raw, err := os.ReadFile(path)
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

// files lists the files that exist now and those a linked checkout may have.
// folder, when set, receives each folder to register before it is listed.
func (s refSurfaces) files(folder func(string)) []string {
	files := append([]string{s.index()}, s.single()...)
	for _, root := range append([]string{s.logs()}, s.refFolders()...) {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || entry == nil {
				return nil
			}
			switch {
			case s.repeatsRefs(path):
				return fs.SkipDir
			case !entry.IsDir():
				files = append(files, path)
			case folder != nil && root != s.logs():
				folder(path)
			}
			return nil
		})
	}
	if folder != nil {
		if info, err := os.Stat(s.checkouts()); err == nil && info.IsDir() {
			folder(s.checkouts())
		}
	}
	entries, err := os.ReadDir(s.checkouts())
	if err != nil {
		return files
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		admin := filepath.Join(s.checkouts(), entry.Name())
		if folder != nil {
			folder(admin)
		}
		for _, name := range linkedCheckoutFiles {
			files = append(files, filepath.Join(admin, name))
		}
	}
	return files
}

func pathWithin(folder, path string) bool { return path == folder || pathBeneath(folder, path) }

func pathBeneath(folder, path string) bool {
	rel, err := filepath.Rel(folder, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}
