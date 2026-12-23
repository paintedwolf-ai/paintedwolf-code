package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// A guard counts only if it rejects oversized files before this read, in
// the same block. Stat and ReadFile must refer to the same declaration.
func boundedRead(r *invariants.Run, f *invariants.GoFile, read *ast.CallExpr) bool {
	fn := f.EnclosingFunc(read.Pos())
	pkg := r.Types().Packages[f.Pkg]
	if fn == nil || pkg == nil {
		return false
	}
	object := func(expr ast.Expr) types.Object {
		if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
			return pkg.Info.ObjectOf(id)
		}
		return nil
	}
	path := object(r.Argument(read, 0))
	if path == nil {
		return false
	}
	var info types.Object
	bounded := false
	for _, stmt := range fn.Body.List {
		if stmt.End() > read.Pos() {
			break
		}
		switch s := stmt.(type) {
		case *ast.AssignStmt:
			for _, lhs := range s.Lhs {
				if obj := object(lhs); obj != nil && (obj == path || obj == info) {
					info, bounded = nil, false
				}
			}
			if len(s.Lhs) != 2 || len(s.Rhs) != 1 {
				continue
			}
			call, ok := s.Rhs[0].(*ast.CallExpr)
			if ok && r.ResolveCall(f, call).Object.Is("os", "Stat") && object(r.Argument(call, 0)) == path {
				info, bounded = object(s.Lhs[0]), false
			}
		case *ast.IfStmt:
			if info == nil || len(s.Body.List) != 1 {
				continue
			}
			if _, ok := s.Body.List[0].(*ast.ReturnStmt); !ok {
				continue
			}
			bounded = bounded || rejectsOversize(r, f, s.Cond, info, pkg.Info)
		}
	}
	return bounded
}

func rejectsOversize(r *invariants.Run, f *invariants.GoFile, cond ast.Expr, info types.Object, facts *types.Info) bool {
	cmp, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	if !ok {
		return false
	}
	if cmp.Op == token.LOR {
		return rejectsOversize(r, f, cmp.X, info, facts) || rejectsOversize(r, f, cmp.Y, info, facts)
	}
	if cmp.Op != token.GTR && cmp.Op != token.GEQ {
		return false
	}
	call, ok := ast.Unparen(cmp.X).(*ast.CallExpr)
	if !ok || !r.ResolveCall(f, call).Object.IsMethod("io/fs", "FileInfo", "Size") {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := ast.Unparen(sel.X).(*ast.Ident)
	return ok && facts.ObjectOf(id) == info
}
