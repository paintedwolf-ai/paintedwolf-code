package vocabsets

import (
	"go/ast"
	"go/token"
	"strconv"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

func extractGoSets(r *invariants.Run) []LiteralSet {
	files := r.GoFiles(invariants.Production, invariants.Source...)
	r.Expect(len(files), "production Go files")
	fset := r.Go().Fset
	var out []LiteralSet
	for _, f := range files {
		rel := "lycaon/" + f.Rel
		if isGeneratedPath(rel) || isGeneratedGoHeader(string(f.Bytes())) {
			continue
		}
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || len(lit.Elts) < 2 {
				return true
			}
			shape, raw, ok := goCompositeStringMembers(lit)
			if !ok {
				return true
			}
			members := invariants.SortedMembers(raw)
			if len(members) < 2 {
				return true
			}
			out = append(out, LiteralSet{
				File:    rel,
				Line:    fset.Position(lit.Pos()).Line,
				Lang:    "go",
				Shape:   shape,
				Members: members,
			})
			return true
		})
	}
	return out
}

func goCompositeStringMembers(lit *ast.CompositeLit) (string, []string, bool) {
	_, isKV := lit.Elts[0].(*ast.KeyValueExpr)
	raw := make([]string, 0, len(lit.Elts))
	for _, elt := range lit.Elts {
		if isKV {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				return "", nil, false
			}
			s, ok := goStringLiteral(kv.Key)
			if !ok {
				return "", nil, false
			}
			raw = append(raw, s)
			continue
		}
		if _, kv := elt.(*ast.KeyValueExpr); kv {
			return "", nil, false
		}
		s, ok := goStringLiteral(elt)
		if !ok {
			return "", nil, false
		}
		raw = append(raw, s)
	}
	if isKV {
		return "map", raw, true
	}
	return "slice", raw, true
}

func goStringLiteral(expr ast.Expr) (string, bool) {
	basic, ok := expr.(*ast.BasicLit)
	if !ok || basic.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(basic.Value)
	if err != nil {
		return "", false
	}
	return s, true
}
