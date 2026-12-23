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
// value of the type they look it up as.
type runVariables map[string]any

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
	names := runVariables{}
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
	if len(names) == 0 {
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
		v[parent] = bucket{}
	}
	if last := parts[len(parts)-1]; v[last] != (bucket{}) {
		v[last] = value
	}
}

// sets returns the variables a condition is tried with: none, all, each alone,
// and all but each. The condition, its argument and the phase name variables too.
func (v runVariables) sets(id, phase string) []map[string]any {
	named := maps.Clone(v)
	_, argument, _ := strings.Cut(id, ":")
	for _, name := range []string{id, argument, phase} {
		if name != "" && v[name] == nil {
			named[name] = true
		}
	}
	names := slices.Sorted(maps.Keys(named))
	sets := []map[string]any{{}, named.variables(func(string) bool { return true })}
	for _, name := range names {
		sets = append(sets,
			named.variables(func(other string) bool { return other == name }),
			named.variables(func(other string) bool { return other != name }))
	}
	return sets
}

// variables builds a run's variables from the names kept. A bucket holds every
// other kept name, so a name is found wherever a condition looks for it.
func (v runVariables) variables(keep func(string) bool) map[string]any {
	leaves := map[string]any{}
	for name, value := range v {
		if value != (bucket{}) && keep(name) {
			leaves[name] = value
		}
	}
	vars := maps.Clone(leaves)
	for name, value := range v {
		if value == (bucket{}) && (keep(name) || len(leaves) == 1) {
			vars[name] = maps.Clone(leaves)
		}
	}
	return vars
}
