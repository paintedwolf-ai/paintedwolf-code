package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// namedCall is one function that a body names, called or passed on.
type namedCall struct {
	fn  *types.Func
	pos token.Pos
	// later says that the name stands in a go statement or a function literal, which
	// need not run where it is written.
	later bool
}

// namedCalls holds what every function below dirs names, in source order. A call through an
// interface or a stored function value names no body.
type namedCalls map[*types.Func]namedBody

type namedBody struct {
	file  *invariants.GoFile
	decl  *ast.FuncDecl
	info  *types.Info
	calls []namedCall
}

func collectNamedCalls(r *invariants.Run, dirs ...string) namedCalls {
	out := namedCalls{}
	for _, pkg := range r.TypedPackages(dirs...) {
		syntax := pkg.Syntax()
		for i, file := range pkg.Files {
			for _, decl := range syntax[i].Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				declared, ok := pkg.Info.Defs[fn.Name].(*types.Func)
				if !ok {
					continue
				}
				body := namedBody{file: file, decl: fn, info: pkg.Info}
				body.collect(fn.Body, false)
				out[declared] = body
			}
		}
	}
	return out
}

func (b *namedBody) collect(root ast.Node, later bool) {
	ast.Inspect(root, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.GoStmt, *ast.FuncLit:
			if !later {
				b.collect(node, true)
				return false
			}
		case *ast.Ident:
			if used, ok := b.info.Uses[node].(*types.Func); ok {
				b.calls = append(b.calls, namedCall{used.Origin(), node.Pos(), later})
			}
		}
		return true
	})
}

// spread adds to set every function that names one of its members and that also holds.
func (n namedCalls) spread(set map[*types.Func]bool, also func(*types.Func) bool) {
	n.spreadCalls(set, also, func(namedCall) bool { return true })
}

func (n namedCalls) spreadCalls(set map[*types.Func]bool, also func(*types.Func) bool, counts func(namedCall) bool) {
	for grown := true; grown; {
		grown = false
		for fn, body := range n {
			if !set[fn] && also(fn) && slices.ContainsFunc(body.calls, func(c namedCall) bool { return counts(c) && set[c.fn] }) {
				set[fn], grown = true, true
			}
		}
	}
}
