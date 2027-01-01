package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	catalogDir = "internal/sourcecatalog"
	watchDir   = "internal/repochange"
)

// catalogLocks are the locks that the readers of one project share with all others,
// or that are taken while such a lock is held.
var catalogLocks = map[string][]string{
	catalogDir: {
		"Catalog.mu", "TreeStores.mu", "TreeStores.treeLifecycle", "storeCore.mu",
		"literalIndexCache.fileMu", "sharedStructureCoordinator.mu", "navigationResources.mu",
	},
	watchDir: {"privateTrees"},
}

var catalogLockRules = []invariants.Invariant{{
	// A lock counts as held from its Lock to the next Unlock in the source, or to the end
	// of the function when that is deferred. Not seen: an early Unlock in a branch that
	// returns ends the hold for what follows, and a call through an interface or a stored
	// function value names no body.
	Name:  "catalog-locks-guard-memory-only",
	Claim: "No function of the source catalog or its watches reaches, by name, a file call on a path while it holds a lock that other projects wait for.",
	Anchors: func() []invariants.Anchor {
		anchors := []invariants.Anchor{invariants.Decl(catalogDir, "rootPlaces")}
		for _, dir := range slices.Sorted(maps.Keys(catalogLocks)) {
			for _, lock := range catalogLocks[dir] {
				anchors = append(anchors, invariants.Decl(dir, lock))
			}
		}
		return anchors
	}(),
	Check: func(r *invariants.Run) {
		bodies := collectNamedCalls(r, "internal")
		reads := map[*types.Func]bool{}
		for _, body := range bodies {
			for _, call := range body.calls {
				if takesPath(call.fn) {
					reads[call.fn] = true
				}
			}
		}
		bodies.spreadCalls(reads, func(*types.Func) bool { return true }, func(c namedCall) bool { return !c.later })
		locks := map[types.Object]bool{}
		for dir, names := range catalogLocks {
			addLocks(locks, r.TypedPackage(dir), names)
		}
		holds := 0
		for _, body := range bodies {
			if catalogLocks[body.file.Dir] == nil {
				continue
			}
			spans := heldSpans(body, locks)
			holds += len(spans)
			for _, call := range body.calls {
				if call.later || !reads[call.fn] || !slices.ContainsFunc(spans, func(s heldSpan) bool { return s.from < call.pos && call.pos < s.to }) {
					continue
				}
				r.ReportAt(call.pos, invariants.ID{Call: "check", Finding: "violation", Key: body.file.Site(call.pos)},
					"%s reads the disk while a catalog lock is held; resolve it before the lock, or remember it in rootPlaces", call.fn.FullName())
			}
		}
		r.Expect(holds, "holds of the shared catalog locks")
	},
}}

// takesPath reports a function that asks the file system about a name.
func takesPath(fn *types.Func) bool {
	if fn.Pkg() == nil {
		return false
	}
	if fn.Pkg().Path() == "path/filepath" {
		return fn.Name() == "EvalSymlinks" || fn.Name() == "Walk" || fn.Name() == "WalkDir" || fn.Name() == "Glob"
	}
	signature, ok := fn.Type().(*types.Signature)
	if fn.Pkg().Path() != "os" || !ok || signature.Params().Len() == 0 || signature.Results().Len() == 0 || strings.HasSuffix(fn.Name(), "env") {
		return false
	}
	named := types.Identical(signature.Params().At(0).Type(), types.Typ[types.String])
	return named && types.Identical(signature.Results().At(signature.Results().Len()-1).Type(), types.Universe.Lookup("error").Type())
}

// addLocks adds each package variable or struct field that names lists.
func addLocks(locks map[types.Object]bool, pkg *invariants.TypedPackage, names []string) {
	for _, lock := range names {
		owner, name, field := strings.Cut(lock, ".")
		found := pkg.Types.Scope().Lookup(owner)
		if found != nil && field {
			found, _, _ = types.LookupFieldOrMethod(found.Type(), true, pkg.Types, name)
		}
		if found != nil {
			locks[found] = true
		}
	}
}

type heldSpan struct{ from, to token.Pos }

// heldSpans finds where body holds one of locks, taken by its own method or handed to a
// function whose name says that it locks.
func heldSpans(body namedBody, locks map[types.Object]bool) []heldSpan {
	lockOf := func(expr ast.Expr) types.Object {
		if address, ok := expr.(*ast.UnaryExpr); ok {
			expr = address.X
		}
		name, _ := expr.(*ast.Ident)
		if selector, ok := expr.(*ast.SelectorExpr); ok {
			name = selector.Sel
		}
		if name != nil && locks[body.info.Uses[name]] {
			return body.info.Uses[name]
		}
		return nil
	}
	open := map[types.Object]token.Pos{}
	var spans []heldSpan
	ast.Inspect(body.decl.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncLit, *ast.DeferStmt:
			return false
		case *ast.CallExpr:
			selector, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			operand := selector.X
			if strings.HasSuffix(selector.Sel.Name, "LockCounted") && len(node.Args) > 0 {
				operand = node.Args[len(node.Args)-1]
			}
			lock := lockOf(operand)
			if lock == nil {
				return true
			}
			if strings.HasSuffix(selector.Sel.Name, "Unlock") {
				if from, held := open[lock]; held {
					spans = append(spans, heldSpan{from, node.Pos()})
					delete(open, lock)
				}
			} else if strings.Contains(selector.Sel.Name, "Lock") {
				open[lock] = node.End()
			}
		}
		return true
	})
	for _, from := range open {
		spans = append(spans, heldSpan{from, body.decl.Body.End()})
	}
	return spans
}
