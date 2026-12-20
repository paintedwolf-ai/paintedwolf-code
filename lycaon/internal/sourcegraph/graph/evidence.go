package graph

import (
	"cmp"
	"maps"
	"path"
	"slices"
)

var semantic = []string{"nodes", "definitions", "refs", "imports", packageRelation, "calls", "unresolved_calls", "call_candidates", "parameters", "arguments", "returns", "edges"}
var historical = []string{"comparison", "changes", "base_calls", "definition_pairs", "changed_values"}

type scope struct{ path, relation string }
type tally struct {
	count   int64
	partial bool
}

type analysis struct {
	// prefix limits analysis to files a path LIKE prefix||'%' can match.
	prefix          string
	navigation      *callIndex
	writes          pythonMutations
	requirements    GoRequirements
	origins         origins
	leftOut         leftOutIndex
	goFunctions     map[goFunction][]decl
	excludedModules map[namespace]bool
	excludedGoDirs  map[string]bool
	incomplete      bool
	packages        map[namespace][]decl
	omissions       []omission
	request         demand
	rows            rows
	counts          map[scope]tally
	docs            []*document
	docByPath       map[string]*document
	modules         map[namespace][]*document
	pythonPackages  pythonPackages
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
	a.pythonPackages = packagesOf(files)
	if a.request["files"] {
		for _, f := range files {
			a.rows.add("files", f.Path, f.Lang, f.Digest)
		}
	}
	if partial {
		a.incomplete = true
		a.rows.add("diagnostics", "inventory_partial", "inventory", "files", nil, nil, nil, nil, nil, nil)
		a.omit(File{}, "inventory_partial")
	}
}

// exclude leaves a file out of a prefix-scoped analysis. It publishes no rows,
// and no call may resolve as if the file could not define the module it names.
func (a *analysis) exclude(f File) {
	if a.excludedModules == nil {
		a.excludedModules = map[namespace]bool{}
	}
	for _, name := range a.pythonPackages.moduleNames(f) {
		a.excludedModules[moduleKey(f.Lang, name)] = true
	}
	if f.Lang == "go" {
		if a.excludedGoDirs == nil {
			a.excludedGoDirs = map[string]bool{}
		}
		a.excludedGoDirs[path.Dir(f.Path)] = true
	}
}

func (a *analysis) omit(f File, reason string) {
	a.omissions = append(a.omissions, omission{f, reason})
	for _, r := range semantic {
		a.gap(f, r, reason, "parse", nil, nil, nil)
	}
}

func (a *analysis) gap(f File, rel, reason, stage string, line, col, id any) {
	if !a.request[rel] {
		return
	}
	k := scope{f.Path, rel}
	old := a.counts[k]
	old.partial = true
	a.counts[k] = old
	a.rows.add("diagnostics", reason, stage, rel, nullable(f.Lang), nullable(f.Path), line, col, id, nil)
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
