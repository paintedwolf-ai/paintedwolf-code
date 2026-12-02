// Package sandboxmark finds the processes still running under this engine's
// sandbox profiles. A sandbox outlives fork, exec, setsid and closed
// descriptors, which is how a daemon escapes every other attribution on macOS.
// Every profile the engine renders lets its processes write one marker file and
// not its sibling; no other profile does both, because both live in the
// control-plane tree that profiles deny unless they name it.
package sandboxmark

import (
	"os"
	"path/filepath"
	"sort"
	"sync"
)

const (
	ownName     = "own"
	foreignName = "foreign"
)

// DirectoryName is the private configuration subdirectory for sandbox marks.
const DirectoryName = "sandbox-marks"

// Owner identifies the project and chat that owns a live launch mark.
type Owner struct {
	ProjectID string
	ChatID    string
}

var liveLaunchMarks = struct {
	mu      sync.RWMutex
	byDir   map[string]Owner
	byOwner map[Owner]map[string]struct{}
}{
	byDir:   make(map[string]Owner),
	byOwner: make(map[Owner]map[string]struct{}),
}

// Launch names one command's independent sandbox mark.
type Launch struct{ dir string }

// Path is the read-only marker that the matching profile admits.
func (m Launch) Path() string {
	if m.dir == "" {
		return ""
	}
	return filepath.Join(m.dir, ownName)
}

// RegisterLaunch associates a live launch mark with its owning project and chat.
func RegisterLaunch(owner Owner, mark Launch) {
	if mark.dir == "" || owner.ProjectID == "" || owner.ChatID == "" {
		return
	}
	liveLaunchMarks.mu.Lock()
	defer liveLaunchMarks.mu.Unlock()
	if prev, ok := liveLaunchMarks.byDir[mark.dir]; ok && prev != owner {
		delete(liveLaunchMarks.byOwner[prev], mark.dir)
		if len(liveLaunchMarks.byOwner[prev]) == 0 {
			delete(liveLaunchMarks.byOwner, prev)
		}
	}
	liveLaunchMarks.byDir[mark.dir] = owner
	dirs := liveLaunchMarks.byOwner[owner]
	if dirs == nil {
		dirs = make(map[string]struct{})
		liveLaunchMarks.byOwner[owner] = dirs
	}
	dirs[mark.dir] = struct{}{}
}

// UnregisterLaunch removes a launch mark from the live chat index without
// deleting its marker files.
func UnregisterLaunch(mark Launch) {
	unregisterMarkDir(mark.dir)
}

// LiveMarks returns the active launch mark directories owned by owner.
func LiveMarks(owner Owner) []string {
	if owner.ProjectID == "" || owner.ChatID == "" {
		return nil
	}
	liveLaunchMarks.mu.RLock()
	dirs := liveLaunchMarks.byOwner[owner]
	if len(dirs) == 0 {
		liveLaunchMarks.mu.RUnlock()
		return nil
	}
	out := make([]string, 0, len(dirs))
	for dir := range dirs {
		out = append(out, dir)
	}
	liveLaunchMarks.mu.RUnlock()
	sort.Strings(out)
	return out
}

func unregisterMarkDir(dir string) {
	if dir == "" {
		return
	}
	liveLaunchMarks.mu.Lock()
	defer liveLaunchMarks.mu.Unlock()
	owner, ok := liveLaunchMarks.byDir[dir]
	if !ok {
		return
	}
	delete(liveLaunchMarks.byDir, dir)
	delete(liveLaunchMarks.byOwner[owner], dir)
	if len(liveLaunchMarks.byOwner[owner]) == 0 {
		delete(liveLaunchMarks.byOwner, owner)
	}
}

// Remove releases the marker after its launch has settled.
func (m Launch) Remove() {
	unregisterMarkDir(m.dir)
	removeMarker(m.dir)
}

// Remove deletes a mark's markers once nothing can run under them.
func Remove(dir string) {
	unregisterMarkDir(dir)
	if removeMarker(dir) {
		// The shared parent goes only once no other marks remain in it.
		_ = os.Remove(filepath.Dir(dir))
	}
}

func removeMarker(dir string) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	_ = os.Remove(filepath.Join(dir, ownName))
	_ = os.Remove(filepath.Join(dir, foreignName))
	return os.Remove(dir) == nil
}
