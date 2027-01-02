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

// Launch names one command's independent sandbox mark.
type Launch struct{ dir string }

// Path is the read-only marker that the matching profile admits.
func (m Launch) Path() string {
	if m.dir == "" {
		return ""
	}
	return filepath.Join(m.dir, ownName)
}

// At names the mark whose markers dir holds.
func At(dir string) Launch { return Launch{dir: dir} }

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
