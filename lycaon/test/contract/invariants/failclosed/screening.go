package failclosed

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/callgraph"
)

const (
	screeningModule  = "github.com/lycaon/lycaon"
	screeningPackage = screeningModule + "/internal/secretmatch"
)

// Text counts as clean when a screen finds nothing in it, so a screen that stops
// with its request must say so. The rule covers what returns matches, what calls
// the matcher, and what walks a value and hands its parts to a function that
// calls it: when one of these asks whether its context has ended, it returns an
// error.
func screeningReportsAnEarlyStop(r *invariants.Run) {
	prog := callgraph.New(r.Types(), screeningModule)
	walkers := map[*types.Func]bool{}
	screens := 0
	eachFunction(prog, func(pkg *invariants.TypedPackage, file *invariants.GoFile, decl *ast.FuncDecl) {
		ast.Inspect(decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			targets := prog.Targets(r, file, pkg.Info, call)
			for _, arg := range call.Args {
				if part, ok := ast.Unparen(arg).(*ast.FuncLit); ok && callsMatcher(r, prog, pkg, file, part.Body) {
					for _, target := range targets {
						walkers[target] = true
					}
				}
			}
			return true
		})
	})
	eachFunction(prog, func(pkg *invariants.TypedPackage, file *invariants.GoFile, decl *ast.FuncDecl) {
		fn, ok := pkg.Info.Defs[decl.Name].(*types.Func)
		if !ok {
			r.Fatalf("%s: %s has no function object", file.Rel, decl.Name.Name)
		}
		if !walkers[fn] && !returnsMatches(fn.Signature()) && !callsMatcher(r, prog, pkg, file, decl.Body) {
			return
		}
		screens++
		for _, pos := range silentStops(pkg.Info, fn.Signature(), decl.Body) {
			r.ReportAt(pos, "%s stops screening when its context ends and returns no error, so the rest of the text counts as clean", decl.Name.Name)
		}
	})
	r.Expect(screens, "functions that screen for secrets")
}

func eachFunction(prog *callgraph.Program, visit func(*invariants.TypedPackage, *invariants.GoFile, *ast.FuncDecl)) {
	for _, pkg := range prog.Scanned {
		for i, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
					visit(pkg, pkg.Files[i], fn)
				}
			}
		}
	}
}

// callsMatcher reports a call of a Matcher method that takes a context.
func callsMatcher(r *invariants.Run, prog *callgraph.Program, pkg *invariants.TypedPackage, file *invariants.GoFile, body ast.Node) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && !found {
			for _, target := range prog.Targets(r, file, pkg.Info, call) {
				found = found || screensWithContext(target)
			}
		}
		return !found
	})
	return found
}

func screensWithContext(fn *types.Func) bool {
	sig := fn.Signature()
	if sig.Recv() == nil || sig.Params().Len() == 0 || !isNamed(sig.Params().At(0).Type(), "context", "Context") {
		return false
	}
	recv := sig.Recv().Type()
	if ptr, ok := recv.(*types.Pointer); ok {
		recv = ptr.Elem()
	}
	return isNamed(recv, screeningPackage, "Matcher")
}

func returnsMatches(sig *types.Signature) bool {
	for i := range sig.Results().Len() {
		if list, ok := sig.Results().At(i).Type().(*types.Slice); ok && isNamed(list.Elem(), screeningPackage, "Match") {
			return true
		}
	}
	return false
}

func isNamed(t types.Type, pkg, name string) bool {
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Name() == name && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkg
}

// silentStops are the places that ask whether a context has ended inside a
// function without an error result.
func silentStops(info *types.Info, sig *types.Signature, body ast.Node) []token.Pos {
	var stops []token.Pos
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			if inner, ok := info.TypeOf(n).(*types.Signature); ok {
				stops = append(stops, silentStops(info, inner, n.Body)...)
			}
			return false
		case *ast.CallExpr:
			selector, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr)
			if ok && (selector.Sel.Name == "Err" || selector.Sel.Name == "Done") &&
				isNamed(info.TypeOf(selector.X), "context", "Context") && !returnsError(sig) {
				stops = append(stops, n.Pos())
			}
		}
		return true
	})
	return stops
}

func returnsError(sig *types.Signature) bool {
	for i := range sig.Results().Len() {
		if types.Identical(sig.Results().At(i).Type(), types.Universe.Lookup("error").Type()) {
			return true
		}
	}
	return false
}
