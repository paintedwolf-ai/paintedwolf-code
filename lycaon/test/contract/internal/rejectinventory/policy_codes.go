package rejectinventory

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strconv"
	"sync"

	"golang.org/x/tools/go/packages"
)

const policyCodeValuePath = "github.com/lycaon/lycaon/internal/policycode/internal/codevalue"

// isPolicyCode reports whether t is the generated policy code value type.
func isPolicyCode(t types.Type) bool {
	if t == nil {
		return false
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Name() == "Code" && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == policyCodeValuePath
}

// policyCodeValue resolves a generated policy code variable to the identifier
// its declaration passes to the constructor, and the zero code to no code.
func policyCodeValue(p *packages.Package, expr ast.Expr) (resolution, bool) {
	if lit, ok := expr.(*ast.CompositeLit); ok && len(lit.Elts) == 0 && isPolicyCode(p.TypesInfo.TypeOf(lit)) {
		return resolution{}, true
	}
	var id *ast.Ident
	switch e := expr.(type) {
	case *ast.Ident:
		id = e
	case *ast.SelectorExpr:
		id = e.Sel
	default:
		return resolution{}, false
	}
	v, ok := p.TypesInfo.Uses[id].(*types.Var)
	if !ok || v.IsField() || v.Parent() != v.Pkg().Scope() || !isPolicyCode(v.Type()) {
		return resolution{}, false
	}
	code, ok := declaredCodeID(p.Fset.Position(v.Pos()).Filename, v.Name())
	if !ok {
		return unresolved("policy code " + v.Name() + " has no constant identifier"), true
	}
	return resolution{codes: []string{code}}, true
}

var codeFiles sync.Map // filename -> map[string]string

func declaredCodeID(filename, name string) (string, bool) {
	cached, ok := codeFiles.Load(filename)
	if !ok {
		ids := map[string]string{}
		if f, err := parser.ParseFile(token.NewFileSet(), filename, nil, 0); err == nil {
			ast.Inspect(f, func(n ast.Node) bool {
				spec, ok := n.(*ast.ValueSpec)
				if !ok {
					return true
				}
				for i, name := range spec.Names {
					if i >= len(spec.Values) {
						break
					}
					call, ok := spec.Values[i].(*ast.CallExpr)
					if !ok || len(call.Args) == 0 {
						continue
					}
					if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if id, err := strconv.Unquote(lit.Value); err == nil {
							ids[name.Name] = id
						}
					}
				}
				return true
			})
		}
		cached, _ = codeFiles.LoadOrStore(filename, ids)
	}
	id, ok := cached.(map[string]string)[name]
	return id, ok
}
