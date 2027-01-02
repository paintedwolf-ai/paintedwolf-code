package graph

import (
	"cmp"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// syntactic relations have rows from the syntax of source files.
var syntactic = []string{"nodes", "definitions", "refs", "imports", "calls", "unresolved_calls", "call_candidates", "parameters", "arguments", "returns", "edges", "exports"}
var semantic = append(slices.Clone(syntactic), "packages")
var historical = []string{"comparison", "changes", "base_calls", "definition_pairs", "changed_values"}

// diagnosticSites is the column that says how many call sites a diagnostic
// stands for.
const diagnosticSites = 9

type scope struct{ path, relation string }
type tally struct {
	count   int64
	partial bool
}

type analysis struct {
	prefix string
	// room is what its statement had to leave free.
	room        int64
	writes      pythonMutations
	origins     origins
	leftOut     leftOutIndex
	goFunctions map[goFunction][]decl
	goFiles     map[string][]goFile
	incomplete  bool
	// alone marks the analysis of one file for its summary, which leaves every
	// name that other files decide as it is written.
	alone     bool
	packages  map[namespace][]decl
	omissions []omission
	request   demand
	rows      rows
	counts    map[scope]tally
	docs      []*document
	docByPath map[string]*document
	modules   map[namespace][]*document
	layout    sourceLayout
	defSpans  map[string]relation.DefinitionSpan
}

func newAnalysis(r rows, request demand) *analysis {
	r["coverage"] = nil
	r["diagnostics"] = nil
	a := &analysis{request: request, rows: r, counts: map[scope]tally{}, docByPath: map[string]*document{}, modules: map[namespace][]*document{}}
	a.origins = a
	return a
}

func (a *analysis) files(files []File, partial bool) {
	if a.request["files"] {
		a.rows["files"] = nil
	}
	a.counts[scope{"", "files"}] = tally{count: int64(len(files)), partial: partial}
	if a.request["files"] {
		for _, f := range files {
			a.rows.add("files", f.Path, f.Lang, f.Digest, nil)
		}
	}
	if partial {
		a.incomplete = true
		a.rows.add("diagnostics", "inventory_partial", "inventory", "files", nil, nil, nil, nil, nil, nil, int64(1))
		a.omit(File{}, "inventory_partial")
	}
}

func (a *analysis) omit(f File, reason string) {
	a.omitWithLoss(f, reason, nil)
}

func (a *analysis) omitWithLoss(f File, reason string, l *loss) {
	a.omissions = append(a.omissions, omission{file: f, reason: reason, loss: l})
	relations := syntactic
	if f.Path == "" {
		relations = semantic
	}
	for _, r := range relations {
		a.gap(f, r, reason, "parse", nil, nil, nil)
	}
}

// unread records the embedded regions of a file that have no facts.
func (a *analysis) unread(f File, gaps []SyntaxGap) {
	for _, g := range gaps {
		for _, rel := range syntactic {
			a.gap(f, rel, g.Reason, "parse", int64(g.Line), int64(g.Column), nil)
		}
	}
}

func (a *analysis) gap(f File, rel, reason, stage string, line, col, id any) {
	// Project manifests can decide an import without being part of the
	// requested prefix. Their own diagnostics belong to their own paths.
	if !a.request[rel] || f.Path != "" && a.prefix != "" && !relation.MatchesPrefix(f.Path, a.prefix) {
		return
	}
	k := scope{f.Path, rel}
	old := a.counts[k]
	old.partial = true
	a.counts[k] = old
	a.rows.add("diagnostics", reason, stage, rel, nullable(f.Lang), nullable(f.Path), line, col, id, nil, int64(1))
}

// partial reports whether any of the relations is incomplete for some path.
func (a *analysis) partial(relations ...string) bool {
	for k, c := range a.counts {
		if c.partial && slices.Contains(relations, k.relation) {
			return true
		}
	}
	return false
}

func (a *analysis) finish() {
	// An omitted input or a compact projection can provide per-path
	// coverage even when no full document remains. Only genuinely empty
	// relations may synthesize a global complete-zero record.
	covered := map[string]bool{}
	for k := range a.counts {
		covered[k.relation] = true
	}
	for r := range a.rows {
		if !covered[r] && len(a.docs) == 0 {
			a.counts[scope{"", r}] = tally{}
		}
	}
	keys := slices.SortedFunc(maps.Keys(a.counts), func(a, b scope) int {
		return cmp.Or(cmp.Compare(a.path, b.path), cmp.Compare(a.relation, b.relation))
	})
	for _, k := range keys {
		c := a.counts[k]
		var omitted any = int64(0)
		if c.partial {
			omitted = nil
		}
		a.rows.add("coverage", k.path, k.relation, bit(!c.partial), c.count, omitted)
	}
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func bit(v bool) int64 {
	if v {
		return 1
	}
	return 0
}
