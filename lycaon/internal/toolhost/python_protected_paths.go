package toolhost

import (
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

// pythonProtectedPaths decides for one program where it reaches protected
// entries. A read waits for the question at the opening, and a change for the
// review of all the program's changes.
type pythonProtectedPaths struct {
	asks tools.FileAsks
	// recorded finishes changes that were reviewed before the engine stopped.
	recorded bool

	mu       sync.Mutex
	reviewed map[string]bool
	// repositories holds the entries of .git that go with a whole repository.
	repositories map[string]bool
}

func newPythonProtectedPaths(tc tools.ToolContext) *pythonProtectedPaths {
	return &pythonProtectedPaths{asks: tc.Files.FileAsks, reviewed: map[string]bool{}, repositories: map[string]bool{}}
}

// review records the files whose changes passed the review. A link that leads
// elsewhere afterwards leads to a file that nobody answered for.
func (p *pythonProtectedPaths) review(paths ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, path := range paths {
		if path != "" {
			p.reviewed[fspath.CanonicalPath(path)] = true
		}
	}
}

// reviewRepositories records the entries of .git whose repository the program
// removes as a whole.
func (p *pythonProtectedPaths) reviewRepositories(paths ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, path := range paths {
		p.repositories[fspath.CanonicalPath(path)] = true
	}
}

// removesWithRepository reports such an entry. Recorded changes passed a review
// that refuses every other change in a .git.
func (p *pythonProtectedPaths) removesWithRepository(path string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.recorded && native.InRepositoryMetadata(path) || p.repositories[path]
}

// admits reports whether the program may use the entry at canonical, a path
// below root.
func (p *pythonProtectedPaths) admits(root, rel, canonical string, use pythondocuments.PathUse, directory bool) bool {
	protected := portablepython.ProtectedPath(root, canonical)
	if p.recorded && (use != pythondocuments.PathLook && use != pythondocuments.PathContent) {
		return !protected && ordinaryWrite(canonical) || filepath.Join(root, filepath.FromSlash(rel)) == canonical
	}
	switch use {
	case pythondocuments.PathContent:
		// A folder on the way to the file shows nothing.
		return !protected || directory || p.asks != nil && p.asks(canonical, false)
	case pythondocuments.PathReplace:
		return !protected || directory || p.asks != nil && p.asks(canonical, true)
	case pythondocuments.PathWrite, pythondocuments.PathRemove:
		if !protected && ordinaryWrite(canonical) {
			return true
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.reviewed[canonical]
	case pythondocuments.PathLook:
	}
	return !protected
}

func ordinaryWrite(path string) bool {
	return confine.ClassifyBlockedWrite(path).Kind == confine.WriteSubjectOrdinary
}
