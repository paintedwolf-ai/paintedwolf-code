package confine

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

const projectFolderMode os.FileMode = 0o755

// ProjectFolderRefusal describes a refused name that project configuration is
// read through, and what the host did about it.
type ProjectFolderRefusal struct {
	// Made are the folders the host created, empty, so the action can run
	// again. It is empty where the refused name was not a new folder.
	Made []string
	// UnfinishedClone is the folder the names lie in when its repository has a
	// commit but was never checked out.
	UnfinishedClone string
}

// projectFolders answers refusals of the names project configuration is read
// through, for one action.
type projectFolders struct {
	// parents maps each name to the folder it lay in when the action began, or
	// to nothing where the host must not create it.
	parents map[string]os.FileInfo
	made    map[string]bool
}

func projectFoldersOf(rules FilesystemRules) projectFolders {
	out := projectFolders{parents: map[string]os.FileInfo{}, made: map[string]bool{}}
	for _, rule := range rules.rules {
		if rule.op != opCreate {
			continue
		}
		for _, m := range rule.matches {
			if m.literal == "" {
				out.parents[m.subpath] = nil
				continue
			}
			var parent os.FileInfo
			if _, err := os.Lstat(m.literal); os.IsNotExist(err) && !m.newFolder {
				parent, _ = os.Stat(filepath.Dir(m.literal))
			}
			out.parents[m.literal] = parent
		}
	}
	return out
}

// answer creates the refused folder and the other missing ones beside it, so
// that a second run finds them all. The sandbox can only refuse the name, not
// tell an empty folder from a prepared one; the host's is empty.
func (p projectFolders) answer(target string, createsDirectory bool) *ProjectFolderRefusal {
	for name := range p.parents {
		if !PathEqual(name, target) {
			continue
		}
		out := &ProjectFolderRefusal{}
		if !createsDirectory || !p.create(name) {
			return out
		}
		above := filepath.Dir(name)
		for beside := range p.parents {
			if filepath.Dir(beside) == above && p.create(beside) {
				out.Made = append(out.Made, beside)
			}
		}
		slices.Sort(out.Made)
		if neverCheckedOut(above) {
			out.UnfinishedClone = above
		}
		return out
	}
	return nil
}

// create reports whether the name is a folder this action's refusals created.
func (p projectFolders) create(name string) bool {
	if p.made[name] {
		return true
	}
	above := filepath.Dir(name)
	now, err := os.Stat(above)
	if err != nil || p.parents[name] == nil || !os.SameFile(p.parents[name], now) {
		return false
	}
	identity, err := fspath.EntryIdentity(above)
	if err != nil {
		return false
	}
	_, _, err = fseffect.MkdirApproved(fseffect.Location{Root: above, Rel: filepath.Base(name)}, identity, projectFolderMode)
	p.made[name] = err == nil
	return err == nil
}

// neverCheckedOut reports a repository at root whose HEAD names a commit while
// it has no index: Git writes the index when a first checkout succeeds.
func neverCheckedOut(root string) bool {
	if _, err := os.Lstat(filepath.Join(root, ".git", "index")); !os.IsNotExist(err) {
		return false
	}
	head := gitLine(root, "HEAD")
	if ref, branch := strings.CutPrefix(head, "ref: "); branch {
		return gitLine(root, ref) != ""
	}
	return head != ""
}

// gitLine reads one short file of the repository at root; a program may have
// put anything there, so whatever is not a regular file inside root reads as empty.
func gitLine(root, name string) string {
	file, err := fseffect.OpenRead(fseffect.Location{Root: root, Rel: filepath.Join(".git", filepath.FromSlash(name))})
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	line, _ := io.ReadAll(io.LimitReader(file, 4096))
	return strings.TrimSpace(string(line))
}
