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
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// LeftOutRecord collects what the walks of one call left out.
type LeftOutRecord struct {
	mu      sync.Mutex
	paths   map[string]hitl.HeldRead
	commits int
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

func (r *LeftOutRecord) addCommits(count int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commits += count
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
	locations, rules := []string{}, []string{}
	for _, held := range r.paths {
		if held.Location != "" && !slices.Contains(locations, held.Location) {
			locations = append(locations, held.Location)
		}
		if held.Rule != "" && !slices.Contains(rules, held.Rule) {
			rules = append(rules, held.Rule)
		}
	}
	slices.Sort(locations)
	slices.Sort(rules)
	out.Facts = out.Facts.WithFeedback(policycode.FilesLeftOut, map[string]any{"left_out_count": len(r.paths), "left_out_locations": locations, "left_out_rules": rules, "left_out_commits": r.commits, "copy_lacks_files": r.copies}, nil)
}

// leftOutFiles answers for one call what its walks pass over.
type leftOutFiles struct {
	holds  func() *hitl.ReadHolds
	places func(entry string) projectroot.FilePlaces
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
// asked for when the first walk needs it, and places tells path rules where a
// found entry lies.
func NewLeftOutFiles(tc ToolContext, changes []string, places func(entry string) projectroot.FilePlaces, holds func() *hitl.ReadHolds) sandbox.LeftOutFiles {
	files := &leftOutFiles{holds: sync.OnceValue(holds), places: places, record: tc.Effects.LeftOut, dirs: map[string]string{}}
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

func (l *leftOutFiles) LeaveCommits(count int) { l.record.addCommits(count) }

func (l *leftOutFiles) ForNames() sandbox.LeftOutFiles {
	return &leftOutFiles{holds: l.holds, places: l.places, branch: l.branch, names: true, changes: l.changes, record: l.record, dirs: map[string]string{}}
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

func (l *leftOutFiles) leave(path string, file hitl.HeldRead) {
	l.record.add(filepath.Clean(path), file)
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
	file := hitl.FoundFile{Path: path, Named: path}
	if l.branch != "" {
		if rel, err := filepath.Rel(l.branch, path); err == nil && filepath.IsLocal(rel) {
			file.Named = rel
		}
	}
	if holds.Ruled {
		file.Places = l.places(path)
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
