package projectpaths

import (
	"io/fs"
	"os"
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
	holds   func() *hitl.ReadHolds
	branch  string
	names   bool
	changes []string
	record  *tools.LeftOutRecord

	mu   sync.Mutex
	dirs map[string]string
	left bool
}

// NewLeftOutFiles binds what holds reads of one call to its record. Holds is
// asked for when the first walk needs it.
func NewLeftOutFiles(tc tools.ToolContext, changes []string, holds func() *hitl.ReadHolds) sandbox.LeftOutFiles {
	canonical := make([]string, 0, len(changes))
	for _, change := range changes {
		canonical = append(canonical, fspath.CanonicalPath(change))
	}
	files := &leftOutFiles{holds: sync.OnceValue(holds), changes: canonical, record: tc.Effects.LeftOut, dirs: map[string]string{}}
	if operation := tc.Invocation.NativeOperation; operation != nil {
		files.names = operation.NamesOnly()
	}
	if branch := strings.TrimSpace(tc.Source.WorkerBranchRoot); branch != "" {
		files.branch = fspath.CanonicalPath(branch)
	}
	return files
}

func (l *leftOutFiles) NamesOnly() bool { return l.names }

func (l *leftOutFiles) LeaveCommits(count int) { l.record.AddCommits(count) }

func (l *leftOutFiles) ForNames() sandbox.LeftOutFiles {
	return &leftOutFiles{holds: l.holds, branch: l.branch, names: true, changes: l.changes, record: l.record, dirs: map[string]string{}}
}

func (l *leftOutFiles) Key() string {
	holds := l.holds()
	switch {
	case holds == nil || l.names && !holds.Ruled:
		return ""
	case l.names:
		return "names:" + holds.Key
	}
	return holds.Key
}

func (l *leftOutFiles) Holds(path string) bool {
	_, held := l.keeps(path)
	return held
}

func (l *leftOutFiles) Leave(path string) bool {
	file, held := l.keeps(path)
	if held {
		l.leave(path, file)
	}
	return held
}

func (l *leftOutFiles) LeaveUnruled(path string) bool {
	file, held := l.keeps(path)
	held = held && file.Rule == ""
	if held {
		l.leave(path, file)
	}
	return held
}

func (l *leftOutFiles) leave(path string, file hitl.HeldRead) {
	l.record.Add(filepath.Clean(path), file)
	l.mu.Lock()
	l.left = true
	l.mu.Unlock()
}

func (l *leftOutFiles) Closes(path string) bool {
	file, held := l.at(path)
	if held {
		l.leave(path, file)
	}
	return held
}

// keeps is at for the kind of call: a sensitive place gives no reason to hide a
// name, but a person's path rule holds for names as well.
func (l *leftOutFiles) keeps(path string) (hitl.HeldRead, bool) {
	file, held := l.at(path)
	return file, held && (!l.names || file.Rule != "")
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
	file := hitl.FoundFile{Path: path, Named: path, Entry: path}
	if info, err := os.Lstat(path); err == nil {
		file.Folder = info.IsDir()
		// A link is judged as a call that names it: by where it leads as well.
		if info.Mode()&fs.ModeSymlink != 0 {
			file.Path = fspath.CanonicalPath(path)
		}
	}
	if l.branch != "" && confine.PathAtOrUnder(file.Path, l.branch) {
		if rel, err := filepath.Rel(l.branch, path); err == nil && filepath.IsLocal(rel) {
			file.Named = rel
		}
	}
	return holds.Of(file)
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
