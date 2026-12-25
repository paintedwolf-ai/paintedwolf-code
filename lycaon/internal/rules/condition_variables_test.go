package rules_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const conditionSources = "../conditions"

// runVariables holds each run variable name the conditions look up, with a
// value of the type they look it up as. A name can be a value in one place and
// hold other variables in another.
type runVariables struct {
	values  map[string]any
	buckets map[string]bool
}

// namedVariables reads the names from the conditions' own lookups: every call
// that passes a literal name to a function whose first parameter is the
// variables. A new lookup joins the sets by itself.
func namedVariables(t *testing.T) runVariables {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(conditionSources, "*.go"))
	testutil.FailErr(t, "list condition sources", err)
	var files []*ast.File
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		testutil.FailErr(t, "parse "+path, err)
		files = append(files, file)
	}
	lookups := map[string]any{}
	for _, file := range files {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && takesVariables(fn) {
				lookups[fn.Name.Name] = lookedUpValue(fn)
			}
		}
	}
	names := runVariables{values: map[string]any{}, buckets: map[string]bool{}}
	for _, file := range files {
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee, _ := call.Fun.(*ast.Ident)
			if callee == nil || lookups[callee.Name] == nil {
				return true
			}
			for _, arg := range call.Args[1:] {
				if literal, ok := arg.(*ast.BasicLit); ok && literal.Kind == token.STRING {
					path, err := strconv.Unquote(literal.Value)
					testutil.FailErr(t, "read variable name", err)
					names.add(path, lookups[callee.Name])
				}
			}
			return true
		})
	}
	if len(names.values) == 0 {
		t.Fatal("no variable lookups in the conditions")
	}
	return names
}

func takesVariables(fn *ast.FuncDecl) bool {
	params := fn.Type.Params.List
	if len(params) == 0 || fn.Type.Results == nil {
		return false
	}
	variables, ok := params[0].Type.(*ast.MapType)
	if !ok {
		return false
	}
	key, _ := variables.Key.(*ast.Ident)
	return key != nil && key.Name == "string"
}

// bucket marks a variable that holds other variables.
type bucket struct{}

func lookedUpValue(fn *ast.FuncDecl) any {
	switch result := fn.Type.Results.List[0].Type.(type) {
	case *ast.MapType:
		return bucket{}
	case *ast.Ident:
		if result.Name == "string" {
			// Every status a lookup compares with accepts this one.
			return string(api.WorkflowRunStatusComplete)
		}
	}
	return true
}

func (v runVariables) add(path string, value any) {
	parts := strings.Split(path, ".")
	for _, parent := range parts[:len(parts)-1] {
		v.buckets[parent] = true
	}
	if last := parts[len(parts)-1]; value == (bucket{}) {
		v.buckets[last] = true
	} else {
		v.values[last] = value
	}
}

// sets returns the variables a condition is tried with: none, all, each alone,
// and all but each. The condition, its argument and the phase name variables too.
func (v runVariables) sets(id, phase string) []map[string]any {
	named := runVariables{values: maps.Clone(v.values), buckets: v.buckets}
	_, argument, _ := strings.Cut(id, ":")
	for _, name := range []string{id, argument, phase} {
		if name != "" && v.values[name] == nil && !v.buckets[name] {
			named.values[name] = true
		}
	}
	all := maps.Clone(named.values)
	for name := range named.buckets {
		all[name] = true
	}
	names := slices.Sorted(maps.Keys(all))
	sets := []map[string]any{{}, named.variables(func(string) bool { return true })}
	for _, name := range names {
		sets = append(sets,
			named.variables(func(other string) bool { return other == name }),
			named.variables(func(other string) bool { return other != name }))
	}
	return sets
}

// variables builds a run's variables from the names kept. A bucket holds every
// other kept value, so a name is found wherever a condition looks for it.
func (v runVariables) variables(keep func(string) bool) map[string]any {
	values := map[string]any{}
	for name, value := range v.values {
		if keep(name) {
			values[name] = value
		}
	}
	vars := maps.Clone(values)
	for name := range v.buckets {
		if keep(name) || len(values) == 1 {
			vars[name] = maps.Clone(values)
		}
	}
	return vars
}
