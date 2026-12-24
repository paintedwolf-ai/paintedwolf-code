package confine

import (
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// ProjectFolderRefusal says what became of a refused name that project
// configuration is read through; empty for every other name.
type ProjectFolderRefusal string

const (
	ProjectFolderRefused ProjectFolderRefusal = "refused"
	// ProjectFolderMade means the host then created the folder, empty.
	ProjectFolderMade ProjectFolderRefusal = "made"
)

const projectFolderMode os.FileMode = 0o755

// projectFolders maps each such name to the identity of the folder it lies in
// when the action began, or to nothing where the host must not create it.
type projectFolders map[string]string

func projectFoldersOf(rules FilesystemRules) projectFolders {
	out := projectFolders{}
	for _, rule := range rules.rules {
		if rule.op != opCreate {
			continue
		}
		for _, m := range rule.matches {
			if m.literal == "" {
				out[m.subpath] = ""
				continue
			}
			parent := ""
			if _, err := os.Lstat(m.literal); os.IsNotExist(err) && !m.newFolder {
				parent, _ = fspath.EntryIdentity(filepath.Dir(m.literal))
			}
			out[m.literal] = parent
		}
	}
	return out
}

// answer creates the folder an action was refused, so that a second run finds
// it. The sandbox can only refuse the name, not tell an empty folder from a
// prepared one; the host's is empty.
func (p projectFolders) answer(target string, createsDirectory bool) ProjectFolderRefusal {
	for name, parent := range p {
		if !PathEqual(name, target) {
			continue
		}
		if createsDirectory && parent != "" {
			loc := fseffect.Location{Root: filepath.Dir(name), Rel: filepath.Base(name)}
			if _, _, err := fseffect.MkdirApproved(loc, parent, projectFolderMode); err == nil {
				return ProjectFolderMade
			}
		}
		return ProjectFolderRefused
	}
	return ""
}
