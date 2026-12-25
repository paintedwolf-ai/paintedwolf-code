package tools

import (
	"path/filepath"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// LeftOutRecord collects what the searches and listings of one call left out.
type LeftOutRecord struct {
	mu    sync.Mutex
	paths map[string]hitl.ApprovalRuleMatch
	// commits are the commits of a history that change left-out files only.
	commits int
}

func (r *LeftOutRecord) add(path string, rule hitl.ApprovalRuleMatch) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paths == nil {
		r.paths = map[string]hitl.ApprovalRuleMatch{}
	}
	r.paths[path] = rule
}

// State puts the count and the rules on the call's result. It says nothing when
// nothing was left out.
func (r *LeftOutRecord) State(out *ToolInvocationOut) {
	if r == nil || out == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.paths) == 0 {
		return
	}
	var patterns []string
	for _, rule := range r.paths {
		if !slices.Contains(patterns, rule.Pattern) {
			patterns = append(patterns, rule.Pattern)
		}
	}
	slices.Sort(patterns)
	out.Facts = out.Facts.WithFeedback(policycode.CoveredFilesLeftOut, map[string]any{"left_out_count": len(r.paths), "left_out_rules": patterns}, nil)
	if r.commits > 0 {
		out.Facts = out.Facts.WithFeedback(policycode.CoveredCommitsLeftOut, map[string]any{"left_out_commits": r.commits}, nil)
	}
}

// leftOutFiles answers for one call what its searches and listings pass over.
type leftOutFiles struct {
	holds  *hitl.ReadHolds
	placer FilePlacer
	record *LeftOutRecord

	mu    sync.Mutex
	known map[string]heldFile
}

type heldFile struct {
	rule hitl.ApprovalRuleMatch
	held bool
}

// NewLeftOutFiles binds the rules that hold reads of one call to the caller's
// folders. Without such rules it leaves out nothing.
func NewLeftOutFiles(tc ToolContext, holds *hitl.ReadHolds) sandbox.LeftOutFiles {
	if holds == nil {
		return nil
	}
	return &leftOutFiles{holds: holds, placer: NewFilePlacer(tc), record: tc.Effects.LeftOut, known: map[string]heldFile{}}
}

func (l *leftOutFiles) Key() string { return l.holds.Key }

func (l *leftOutFiles) Holds(path string) bool { return l.at(path).held }

func (l *leftOutFiles) Leave(path string) bool {
	file := l.at(path)
	if file.held {
		l.record.add(filepath.Clean(path), file.rule)
	}
	return file.held
}

func (l *leftOutFiles) LeaveCommits(count int) {
	if l.record == nil {
		return
	}
	l.record.mu.Lock()
	defer l.record.mu.Unlock()
	l.record.commits += count
}

func (l *leftOutFiles) at(path string) heldFile {
	path = filepath.Clean(path)
	l.mu.Lock()
	known, ok := l.known[path]
	l.mu.Unlock()
	if ok {
		return known
	}
	var file heldFile
	places := l.placer.Of(path)
	// An attached folder is where a search starts, not what it finds.
	if slices.ContainsFunc(places, func(place projectroot.Place) bool { return place.Rel != "." }) {
		file.rule, file.held = l.holds.Of(fspath.CanonicalPath(path), places)
	}
	l.mu.Lock()
	l.known[path] = file
	l.mu.Unlock()
	return file
}
