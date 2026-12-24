package graph

import (
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// MaxQuestionCalls is how many calls one question may bind. From a cold disk the
// slowest of four measured projects took 14.8 µs a call, so this many take half
// of the 15 seconds that a question may last on an idle machine.
const MaxQuestionCalls = 500_000

// storedQuestion is a question together with what it can touch.
type storedQuestion struct {
	relation.Question
	files []*storedFile
	// sites is set when every open call is wanted, not only how many there are.
	sites bool
	// targets are the positions of the asked declaration in each file that has it.
	targets map[int64][]int
}

func (q *storedQuestion) named() bool { return q.Callee != "" }

// takes reports whether calls of a declaration belong to the answer.
func (q *storedQuestion) takes(callee decl) bool { return !q.named() || callee.qualified == q.Callee }

// question finds the files and calls that a question can touch.
func (s *Stored) question(asked relation.Question, tables []string) (*storedQuestion, error) {
	q := &storedQuestion{Question: asked, sites: slices.Contains(tables, "unresolved_calls") || slices.Contains(tables, "call_candidates")}
	for _, file := range s.files {
		if asked.Path != "" && file.Path != asked.Path || !relation.MatchesPrefix(file.Path, asked.Prefix) {
			continue
		}
		q.files = append(q.files, file)
	}
	if q.sites {
		// Every open call is a row of the answer, whatever it says.
		q.Callee = ""
	}
	if !q.named() {
		return q, nil
	}
	q.targets = map[int64][]int{}
	// A file calls the declaration by some last part of its whole name.
	for own, dotted := q.Callee, true; dotted; _, own, dotted = strings.Cut(own, ".") {
		placed, err := s.facts.Qualified(own)
		if err != nil {
			return nil, err
		}
		for i, p := range placed {
			if dec := s.decls(placed[i:i+1], nil); len(dec) > 0 && dec[0].qualified == q.Callee {
				q.targets[p.File] = append(q.targets[p.File], p.Slot)
			}
		}
	}
	return q, s.err
}

// openCalls counts calls that nothing is proven for. One row stands for all of
// a file with the same reason.
type openCalls map[relation.UnresolvedCallReason][]any

func (o openCalls) add(a *analysis, file File, reason relation.UnresolvedCallReason, count int) {
	if count == 0 {
		return
	}
	if row := o[reason]; row != nil {
		row[diagnosticSites] = row[diagnosticSites].(int64) + int64(count)
		return
	}
	a.gap(file, "calls", string(reason), "resolution", nil, nil, nil)
	found := a.rows["diagnostics"]
	o[reason] = found[len(found)-1]
	o[reason][diagnosticSites] = int64(count)
}

// Answer gives visit the rows of one file after the other, so that nobody has
// to hold more of them than wanted. It refuses a question that needs too many
// calls before it reads one.
func (s *Stored) Answer(asked relation.Question, tables []string, visit func(map[string][][]any) error) error {
	q, err := s.question(asked, tables)
	if err != nil {
		return err
	}
	want := demand{}
	for _, table := range tables {
		want[table] = true
	}
	if want.calls() {
		if err := q.admit(MaxQuestionCalls); err != nil {
			return err
		}
	}
	s.bound = map[boundKey]boundReference{}
	s.narrower = q.within(q.total() / 2)
	a := newAnalysis(rows{}, want)
	listed := make([]File, len(q.files))
	for i, file := range q.files {
		listed[i] = file.File
	}
	a.files(listed, s.partial && asked.Path == "")
	a.leftOut = s.leftOut
	a.leftOut.emitted = map[namespace]bool{}
	// What is left out anywhere is known before the first call is bound.
	a.omissions = slices.Clone(s.omitted)
	for _, file := range q.files {
		s.cover(a, file)
		if want["imports"] {
			s.imports(a, file)
		}
		if want.calls() {
			s.calls(a, file, q)
		}
		if s.err != nil {
			return s.err
		}
		if err := visit(a.rows); err != nil {
			return err
		}
		clear(a.rows)
	}
	for table := range want {
		a.rows[table] = nil
	}
	a.finish()
	return visit(a.rows)
}

func (q *storedQuestion) total() int {
	total := 0
	for _, file := range q.files {
		total += file.calls
	}
	return total
}

// admit refuses a question that needs more than limit calls. One about a single
// declaration reads only the calls that run it.
func (q *storedQuestion) admit(limit int) error {
	if q.named() {
		return nil
	}
	if total := q.total(); total > limit {
		return &relation.TooLarge{Question: q.Question, Calls: total, Limit: limit, Within: q.within(limit)}
	}
	return nil
}

// within is the directory with the most calls that is no larger than limit, or
// empty when none is. A path is counted as LIKE compares it, which can put
// several directories into one question. No question names a directory with %.
func (q *storedQuestion) within(limit int) string {
	own := map[string]int{}
	for _, file := range q.files {
		calls := file.calls
		for i, r := range file.Path {
			if r == '/' && i+1 > len(q.Prefix) {
				own[file.Path[:i+1]] += calls
			}
		}
	}
	dirs := slices.DeleteFunc(slices.Sorted(maps.Keys(own)), func(dir string) bool {
		return strings.Contains(dir, "%") || own[dir] == 0 || own[dir] > limit
	})
	slices.SortStableFunc(dirs, func(a, b string) int { return own[b] - own[a] })
	for _, dir := range dirs {
		total := 0
		for _, file := range q.files {
			if relation.MatchesPrefix(file.Path, dir) {
				total += file.calls
			}
		}
		if total <= limit {
			return dir
		}
	}
	return ""
}
