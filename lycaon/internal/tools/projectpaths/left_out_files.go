package projectpaths

import (
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
)

// leftOutFiles answers for one call what its walks pass over.
type leftOutFiles struct {
	holds  func() *hitl.ReadHolds
	branch string
	names  bool
	// changes are the places the call changes. Its question about one covers
	// everything in it.
	changes []string
	record  *tools.LeftOutRecord

	mu   sync.Mutex
	dirs map[string]string
	left bool
}

// NewLeftOutFiles binds what holds reads of one call to its record. Holds is
// asked for when the first walk needs it.
func NewLeftOutFiles(tc tools.ToolContext, changes []string, holds func() *hitl.ReadHolds) sandbox.LeftOutFiles {
	files := &leftOutFiles{holds: sync.OnceValue(holds), record: tc.Effects.LeftOut, dirs: map[string]string{}}
	if operation := tc.Invocation.NativeOperation; operation != nil {
		files.names = operation.NamesOnly()
	}
	if branch := strings.TrimSpace(tc.Source.WorkerBranchRoot); branch != "" {
		files.branch = fspath.CanonicalPath(branch)
	}
	for _, path := range changes {
		files.changes = append(files.changes, fspath.CanonicalPath(path))
	}
	return files
}

func (l *leftOutFiles) NamesOnly() bool { return l.names }

func (l *leftOutFiles) Key() string {
	if holds := l.holds(); holds != nil {
		return holds.Key
	}
	return ""
}

func (l *leftOutFiles) Holds(path string) bool {
	_, held := l.at(path)
	return held
}

func (l *leftOutFiles) Leave(path string) bool {
	file, held := l.at(path)
	if held {
		l.record.Add(filepath.Clean(path), file)
		l.mu.Lock()
		l.left = true
		l.mu.Unlock()
	}
	return held
}

func (l *leftOutFiles) CopyLacks() bool {
	l.mu.Lock()
	left := l.left
	l.mu.Unlock()
	if left {
		l.record.CopyLacks()
	}
	return left
}

func (l *leftOutFiles) at(path string) (hitl.HeldRead, bool) {
	holds := l.holds()
	if holds == nil {
		return hitl.HeldRead{}, false
	}
	dir, name := filepath.Split(filepath.Clean(path))
	path = filepath.Join(l.canonicalDir(dir), name)
	for _, changed := range l.changes {
		if confine.PathAtOrUnder(path, changed) {
			return hitl.HeldRead{}, false
		}
	}
	named := path
	if l.branch != "" {
		if rel, err := filepath.Rel(l.branch, path); err == nil && filepath.IsLocal(rel) {
			named = rel
		}
	}
	return holds.Of(path, named)
}

// A walk asks for every entry of a directory in turn.
const rememberedDirs = 1024

func (l *leftOutFiles) canonicalDir(dir string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	canonical, ok := l.dirs[dir]
	if !ok {
		canonical = fspath.CanonicalPath(dir)
		if len(l.dirs) >= rememberedDirs {
			clear(l.dirs)
		}
		l.dirs[dir] = canonical
	}
	return canonical
}
