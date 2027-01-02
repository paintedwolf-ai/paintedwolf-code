package graph

import (
	"cmp"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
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
	// declares are the files with a definition that is asked for, or nil for all.
	declares map[string]bool
	// names are what the asked declaration can be called while files are unread.
	names map[string]bool
}

func (q *storedQuestion) named() bool { return q.Callee != "" }

// takes reports whether calls of a declaration belong to the answer.
func (q *storedQuestion) takes(callee decl) bool { return !q.named() || callee.qualified == q.Callee }

// defines reports whether a definition belongs to the answer.
func (q *storedQuestion) defines(dec decl) bool {
	return (q.Name == "" || dec.name == q.Name) && (q.Qualified == "" || dec.qualified == q.Qualified)
}

// imports reports whether an import can be of the asked module.
func (q *storedQuestion) imports(imp filefacts.Import) bool {
	last := lastSegment(q.Module)
	return q.Module == "" || lastSegment(imp.Module.Name) == last || imp.Name == last
}

// word is what a file has to say to matter to a question by name. A name that
// the graph made up is in no text, but the one around it can be.
func (q *storedQuestion) word() string {
	name := cmp.Or(q.Callee, q.Name, q.Qualified, q.Module)
	for strings.HasPrefix(lastSegment(name), anonymousName) {
		name = strings.TrimSuffix(strings.TrimSuffix(name, lastSegment(name)), ".")
	}
	return lastSegment(name)
}

// asks reports whether a reference can mean the asked declaration, so that
// files which decide it have to be read.
func (q *storedQuestion) asks(ref filefacts.Reference) bool {
	return q.names == nil || ref.Name == "" || q.names[strings.ToLower(lastSegment(ref.Name))]
}

func needsFacts(tables []string) bool {
	return slices.ContainsFunc(tables, func(t string) bool {
		return t != "files" && t != "coverage" && t != "diagnostics" && t != "snapshot" && t != "capabilities"
	})
}

func askedFor(asked relation.Question, tables []string) *storedQuestion {
	q := &storedQuestion{Question: asked, sites: slices.Contains(tables, "unresolved_calls") || slices.Contains(tables, "call_candidates")}
	if q.sites {
		// Every open call is a row of the answer, whatever it says.
		q.Callee = ""
	}
	return q
}

func (q *storedQuestion) allFiles() bool {
	return q.Path == "" && q.Prefix == "" && q.word() == ""
}

// need asks for the unread files that the question is about: all in its path,
// and otherwise those that can declare, pass on or call the asked declaration.
// Nothing less than every file answers a question over everything.
func (s *Stored) need(q *storedQuestion, tables []string) error {
	unread := s.facts.Unread
	if unread.Left() == 0 || !needsFacts(tables) {
		return nil
	}
	if q.allFiles() {
		return &relation.Filling{Read: unread.Total - unread.Left(), Total: unread.Total}
	}
	if q.Path != "" || q.Prefix != "" {
		for _, file := range q.files {
			if file.unread {
				unread.Read(file.Path)
			}
		}
	} else if err := s.search(q); err != nil {
		return err
	}
	if unread.Wanted() {
		return filefacts.ErrUnread
	}
	return nil
}

// search follows the asked name through every module that passes it on.
func (s *Stored) search(q *storedQuestion) error {
	var paths []string
	for _, file := range q.files {
		if file.unread {
			paths = append(paths, file.Path)
		}
	}
	q.names = map[string]bool{}
	find := func(name string) {
		if name = strings.ToLower(name); !s.facts.Unread.Settled("", name) {
			s.facts.Unread.Search("", name, paths)
		}
	}
	for _, file := range q.files {
		if name := qualify(file.File, file.module, 0, ""); file.unread && (name == q.Name || name == q.Qualified) {
			s.facts.Unread.Read(file.Path)
		}
	}
	for names := []string{q.word()}; len(names) > 0; names = names[1:] {
		name := names[0]
		if q.names[strings.ToLower(name)] {
			continue
		}
		q.names[strings.ToLower(name)] = true
		find(name)
		if err := s.facts.Aliases(name, func(alias, file string) {
			names = append(names, alias)
			// An import of this kind says the module and a name of its own.
			if alias == "default" {
				stem := strings.TrimSuffix(path.Base(file), path.Ext(file))
				if stem == "index" {
					stem = path.Base(path.Dir(file))
				}
				find(stem)
			}
		}); err != nil {
			return err
		}
	}
	return nil
}

// question finds the files and calls that a question can touch.
func (s *Stored) question(asked relation.Question, tables []string) (*storedQuestion, error) {
	q := askedFor(asked, tables)
	for _, file := range s.files {
		if asked.Path != "" && file.Path != asked.Path || !relation.MatchesPrefix(file.Path, asked.Prefix) {
			continue
		}
		q.files = append(q.files, file)
	}
	if q.named() {
		q.targets = map[int64][]int{}
		s.qualified(q.Callee, func(p filefacts.Placed, _ decl) { q.targets[p.File] = append(q.targets[p.File], p.Slot) })
	}
	if name := cmp.Or(q.Qualified, q.Name); name != "" {
		q.declares = map[string]bool{}
		for _, file := range q.files {
			if qualify(file.File, file.module, 0, "") == name {
				q.declares[file.Path] = true
			}
		}
		if q.Qualified != "" {
			s.qualified(name, func(_ filefacts.Placed, dec decl) { q.declares[dec.file] = true })
		} else {
			for _, dec := range s.decls(s.facts.Named(name)) {
				q.declares[dec.file] = true
			}
		}
	}
	return q, s.err
}

// qualified visits the declarations with this whole name. Their files know
// them by some last part of it.
func (s *Stored) qualified(name string, visit func(filefacts.Placed, decl)) {
	for own, dotted := name, true; dotted; _, own, dotted = strings.Cut(own, ".") {
		placed, err := s.facts.Qualified(own)
		if err != nil {
			s.fail(err)
		}
		for i, p := range placed {
			if dec := s.decls(placed[i:i+1], nil); len(dec) > 0 && dec[0].qualified == name {
				visit(p, dec[0])
			}
		}
	}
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
	if err := s.need(q, tables); err != nil {
		return err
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
		s.asks = true
		s.cover(a, file, q)
		if want["imports"] {
			s.imports(a, file, q)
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
	if s.facts.Unread.Wanted() {
		return filefacts.ErrUnread
	}
	for table := range want {
		a.rows[table] = nil
	}
	a.finish()
	s.defSpans = a.defSpans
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
