package rejectinventory

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/pkg/api"
)

// emission is one recognized code-carrying node.
type emission struct {
	kind        Kind
	target      string
	code        ast.Expr
	resultIndex int
	authority   bool
	forwarder   *forwarder
}

// emissionsOf returns all code-carrying emissions on node n.
func (s *scan) emissionsOf(p *packages.Package, n ast.Node) []emission {
	switch node := n.(type) {
	case *ast.CompositeLit:
		tv, ok := p.TypesInfo.Types[node]
		if !ok || !s.isCarrier(tv.Type) {
			return nil
		}
		var code ast.Expr
		authority := false
		for _, elt := range node.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				continue
			}
			switch key.Name {
			case "Code":
				code = kv.Value
			case "FailureClass":
				authority = authorityClass(p, kv.Value)
			}
		}
		if code == nil {
			return nil
		}
		return []emission{{kind: KindCarrierLiteral, target: typeKey(namedOf(tv.Type)), code: code, authority: authority}}
	case *ast.AssignStmt:
		if len(node.Lhs) == 0 || len(node.Rhs) == 0 {
			return nil
		}
		authByBase := map[string]bool{}
		if len(node.Lhs) == len(node.Rhs) {
			for i, lhs := range node.Lhs {
				sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "FailureClass" {
					continue
				}
				if tv, ok := p.TypesInfo.Types[sel.X]; ok && s.isCarrier(tv.Type) && authorityClass(p, node.Rhs[i]) {
					authByBase[types.ExprString(ast.Unparen(sel.X))] = true
				}
			}
		}
		var out []emission
		for i, lhs := range node.Lhs {
			sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Code" {
				continue
			}
			tv, ok := p.TypesInfo.Types[sel.X]
			if !ok || !s.isCarrier(tv.Type) {
				continue
			}
			var rhs ast.Expr
			resultIndex := 0
			if len(node.Rhs) == len(node.Lhs) {
				rhs = node.Rhs[i]
			} else {
				// Multi-return call assignment (e.g. out, r.Code = fn()): resolve
				// the LHS position's return slot from the single call expression.
				rhs = node.Rhs[0]
				resultIndex = i
			}
			out = append(out, emission{
				kind:        KindCarrierAssign,
				target:      typeKey(namedOf(tv.Type)) + ".Code",
				code:        rhs,
				resultIndex: resultIndex,
				authority:   authByBase[types.ExprString(ast.Unparen(sel.X))],
			})
		}
		return out
	case *ast.CallExpr:
		fn := calledFunc(p, node)
		if fn == nil {
			return nil
		}
		if fn.Pkg() != nil && fn.Pkg().Path() == safecmdPath && fn.Name() == "Reject" && len(node.Args) > 0 {
			return []emission{{kind: KindSafecmdReject, target: fn.FullName(), code: node.Args[0]}}
		}
		if fw, ok := s.forwarders[fn.FullName()]; ok && fw.index < len(node.Args) {
			return []emission{{kind: KindForwarderCall, target: fn.FullName(), code: node.Args[fw.index], authority: fw.authority, forwarder: &fw}}
		}
	}
	return nil
}

// emissionOf returns the single code expression of an emission node, if any.
func (s *scan) emissionOf(p *packages.Package, n ast.Node) (emission, bool) {
	ems := s.emissionsOf(p, n)
	if len(ems) == 0 {
		return emission{}, false
	}
	return ems[0], true
}

// authorityClass reports a FailureClass value naming a policy or isolation refusal.
func authorityClass(p *packages.Package, expr ast.Expr) bool {
	tv, ok := p.TypesInfo.Types[expr]
	if !ok || tv.Value == nil {
		return false
	}
	class := strings.Trim(tv.Value.ExactString(), `"`)
	return class == api.FailureClassPolicyRejection || class == api.FailureClassIsolationRejection
}

func authorityCode(code string) bool {
	_, ok := isolation.Lookup(code)
	return ok
}

func calledFunc(p *packages.Package, call *ast.CallExpr) *types.Func {
	var id *ast.Ident
	switch f := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.IndexExpr:
		return calledFunc(p, &ast.CallExpr{Fun: f.X})
	default:
		return nil
	}
	fn, _ := p.TypesInfo.Uses[id].(*types.Func)
	if fn != nil {
		return fn.Origin()
	}
	return nil
}

func paramIndex(p *packages.Package, fd *ast.FuncDecl, expr ast.Expr) (int, bool) {
	id, ok := ast.Unparen(stripConversion(p, expr)).(*ast.Ident)
	if !ok {
		return 0, false
	}
	obj := p.TypesInfo.Uses[id]
	i := 0
	for _, field := range fd.Type.Params.List {
		if len(field.Names) == 0 {
			i++
			continue
		}
		for _, name := range field.Names {
			if obj != nil && p.TypesInfo.Defs[name] == obj {
				return i, true
			}
			i++
		}
	}
	return 0, false
}

// stripConversion removes a type conversion such as api.ErrorCode(code).
func stripConversion(p *packages.Package, expr ast.Expr) ast.Expr {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return expr
	}
	if tv, ok := p.TypesInfo.Types[call.Fun]; ok && tv.IsType() {
		return call.Args[0]
	}
	return expr
}

func (s *scan) findForwarders() {
	for changed := true; changed; {
		changed = false
		for key, d := range s.decls {
			if _, known := s.forwarders[key]; known {
				continue
			}
			ast.Inspect(d.decl.Body, func(n ast.Node) bool {
				if _, found := s.forwarders[key]; found {
					return false
				}
				for _, em := range s.emissionsOf(d.pkg, n) {
					if idx, isParam := paramIndex(d.pkg, d.decl, em.code); isParam {
						s.forwarders[key] = forwarder{index: idx, authority: em.authority, decl: d, node: n}
						changed = true
						return false
					}
				}
				return true
			})
		}
	}
}
