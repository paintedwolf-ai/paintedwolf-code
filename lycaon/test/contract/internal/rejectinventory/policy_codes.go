package rejectinventory

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/tools/go/packages"
)

const (
	policyCodeValuePath = "github.com/lycaon/lycaon/internal/policycode/internal/codevalue"
	policyCodeTree      = "github.com/lycaon/lycaon/internal/policycode"
)

// isPolicyCode reports whether t is the generated policy code value type.
func isPolicyCode(t types.Type) bool {
	if t == nil {
		return false
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Name() == "Code" && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == policyCodeValuePath
}

// policyCodeLookup reports a policycode function that resolves an identifier
// read from data to its declared code, such as registered.Lookup or
// registered.In: its code is the identifier its last argument holds.
func policyCodeLookup(fn *types.Func) bool {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() != nil || sig.Params().Len() == 0 || sig.Results().Len() == 0 || fn.Pkg() == nil {
		return false
	}
	path := fn.Pkg().Path()
	if path != policyCodeTree && !strings.HasPrefix(path, policyCodeTree+"/") {
		return false
	}
	param, ok := sig.Params().At(sig.Params().Len() - 1).Type().Underlying().(*types.Basic)
	return ok && param.Info()&types.IsString != 0 && isPolicyCode(sig.Results().At(0).Type())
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
	if code, ok := declaredCodeID(p.Fset.Position(v.Pos()).Filename, v.Name()); ok {
		return resolution{codes: []string{code}}, true
	}
	// A package variable naming another code, such as a fixture's refusal,
	// holds the code its initializer names.
	if init := packageVarInit(p, v); init != nil {
		if code, ok := policyCodeValue(p, init); ok {
			return code, true
		}
	}
	return unresolved("policy code " + v.Name() + " has no constant identifier"), true
}

// packageVarInit returns the initializer of v when p declares it.
func packageVarInit(p *packages.Package, v *types.Var) ast.Expr {
	if v.Pkg() != p.Types {
		return nil
	}
	for _, f := range p.Syntax {
		for _, decl := range f.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if p.TypesInfo.Defs[name] == v && i < len(vs.Values) {
						return vs.Values[i]
					}
				}
			}
		}
	}
	return nil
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
