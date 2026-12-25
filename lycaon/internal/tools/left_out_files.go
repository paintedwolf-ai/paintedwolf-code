package tools

import (
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// LeftOutRecord collects what the walks of one call left out.
type LeftOutRecord struct {
	mu    sync.Mutex
	paths map[string]hitl.HeldRead
	// copies is set when a copy or an archive lacks what was left out.
	copies bool
}

func (r *LeftOutRecord) add(path string, held hitl.HeldRead) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paths == nil {
		r.paths = map[string]hitl.HeldRead{}
	}
	r.paths[path] = held
}

// State puts the count and the kinds of file on the call's result. It says
// nothing when nothing was left out.
func (r *LeftOutRecord) State(out *ToolInvocationOut) {
	if r == nil || out == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.paths) == 0 {
		return
	}
	locations := []string{}
	for _, held := range r.paths {
		if held.Location != "" && !slices.Contains(locations, held.Location) {
			locations = append(locations, held.Location)
		}
	}
	slices.Sort(locations)
	out.Facts = out.Facts.WithFeedback(policycode.FilesLeftOut, map[string]any{"left_out_count": len(r.paths), "left_out_locations": locations, "copy_lacks_files": r.copies}, nil)
}

// leftOutFiles answers for one call what its walks pass over.
type leftOutFiles struct {
	holds  func() *hitl.ReadHolds
	branch string
	names  bool
	// changes are the places the call changes. Its question about one covers
	// everything in it.
	changes []string
	record  *LeftOutRecord

	mu   sync.Mutex
	dirs map[string]string
	left bool
}

// NewLeftOutFiles binds what holds reads of one call to its record. Holds is
// asked for when the first walk needs it.
func NewLeftOutFiles(tc ToolContext, changes []string, holds func() *hitl.ReadHolds) sandbox.LeftOutFiles {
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
		l.record.add(filepath.Clean(path), file)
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
	if left && l.record != nil {
		l.record.mu.Lock()
		l.record.copies = true
		l.record.mu.Unlock()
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
