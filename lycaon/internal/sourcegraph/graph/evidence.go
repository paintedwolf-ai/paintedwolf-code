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
	prefix            string
	writes            pythonMutations
	requirements      GoRequirements
	goFunctions       map[goFunction][]binding
	goDirs            map[string][]*document
	missingModules    map[namespace]bool
	missingPaths      map[string]bool
	missingLangs      map[string]bool
	missingGoDirs     map[string]bool
	missingGoTestDirs map[string]bool
	incomplete        bool
	packages          map[namespace][]binding
	omissions         []omission
	request           demand
	rows              rows
	counts            map[scope]tally
	docs              []*document
	byPath            map[string]*document
	modules           map[namespace][]*document
	moduleIndex       moduleIndex
}

func newAnalysis(r rows, request demand) *analysis {
	r["coverage"] = nil
	r["diagnostics"] = nil
	return &analysis{
		request: request,
		rows:    r,
		counts:  map[scope]tally{},
		byPath:  map[string]*document{},
		goDirs:  map[string][]*document{},
		modules: map[namespace][]*document{},
	}
}

func (a *analysis) files(files []File, partial bool, mi moduleIndex) {
	if a.request["files"] {
		a.rows["files"] = nil
	}
	a.counts[scope{"", "files"}] = tally{count: int64(len(files)), partial: partial}
	a.moduleIndex = mi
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

// exclude leaves a file out of a scoped analysis. It publishes no rows, but
// no call may resolve as if the file could not define the module it names.
func (a *analysis) exclude(f File) {
	if a.missingModules == nil {
		a.missingModules = map[namespace]bool{}
	}
	if a.missingPaths == nil {
		a.missingPaths = map[string]bool{}
	}
	if a.missingLangs == nil {
		a.missingLangs = map[string]bool{}
	}
	if a.missingGoDirs == nil {
		a.missingGoDirs = map[string]bool{}
	}
	if a.missingGoTestDirs == nil {
		a.missingGoTestDirs = map[string]bool{}
	}
	if f.Path != "" {
		a.missingPaths[f.Path] = true
		if f.Lang == "go" {
			if isGoTestFile(f.Path) {
				a.missingGoTestDirs[path.Dir(f.Path)] = true
			} else {
				a.missingGoDirs[path.Dir(f.Path)] = true
			}
		}
	}
	if f.Lang != "" {
		a.missingLangs[f.Lang] = true
	}
	for _, name := range a.moduleIndex.omittedModuleNames(f) {
		a.missingModules[moduleKey(f.Lang, name)] = true
	}
}

func (a *analysis) omit(f File, reason string) {
	if f.Path != "" {
		a.exclude(f)
	}
	a.recordOmission(f, reason)
}

func (a *analysis) recordOmission(f File, reason string) {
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
