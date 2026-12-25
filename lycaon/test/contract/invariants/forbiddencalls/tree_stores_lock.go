package forbiddencalls

import (
	"go/ast"
	"go/token"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var treeStoresLock = []invariants.Invariant{{
	Name:    "tree-stores-mu-forbids-file-io",
	Claim:   "TreeStores.mu guards in-memory store maps only: no filesystem call may execute while it is held, directly or through a same-package helper, so an unresponsive volume cannot stall other projects.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/sourcecatalog", "TreeStores.mu")},
	Check: func(r *invariants.Run) {
		files := r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest && f.Dir == "internal/sourcecatalog" }, "internal/sourcecatalog")
		ioFuncs := sourceCatalogIOFuncs(files)
		for _, f := range files {
			f.Funcs(func(fn *ast.FuncDecl) {
				if fn.Recv == nil || fn.Body == nil {
					return
				}
				if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); !ok || invariants.TypeName(star) != "TreeStores" {
					return
				}
				for _, hit := range lockedTreeStoreIOCalls(fn, ioFuncs) {
					r.ReportAt(hit.pos, f.RelPath+":"+fn.Name.Name+":"+hit.callee, "%s calls %s (filesystem I/O) while TreeStores.mu is held", fn.Name.Name, hit.callee)
				}
			})
		}
	},
}}

type treeStoreIOHit struct {
	pos    token.Pos
	callee string
}

var treeStoreForbiddenIO = map[string]bool{
	"filepath.EvalSymlinks": true,
	"filepath.Walk":         true,
	"filepath.WalkDir":      true,
	"os.Lstat":              true,
	"os.Mkdir":              true,
	"os.MkdirAll":           true,
	"os.Open":               true,
	"os.OpenFile":           true,
	"os.OpenRoot":           true,
	"os.ReadDir":            true,
	"os.ReadFile":           true,
	"os.Readlink":           true,
	"os.Remove":             true,
	"os.RemoveAll":          true,
	"os.Rename":             true,
	"os.Stat":               true,
	"os.WriteFile":          true,
}

// sourceCatalogIOFuncs returns the set of package-level and method names in
// internal/sourcecatalog that reach a forbidden filesystem call transitively.
func sourceCatalogIOFuncs(files []*invariants.GoFile) map[string]bool {
	direct := map[string]bool{}
	edges := map[string][]string{}
	for _, f := range files {
		f.Funcs(func(fn *ast.FuncDecl) {
			if fn.Body == nil {
				return
			}
			name := fn.Name.Name
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n.(type) {
				case *ast.GoStmt, *ast.FuncLit:
					return false
				}
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fun := call.Fun.(type) {
				case *ast.SelectorExpr:
					q := exprString(fun)
					if treeStoreForbiddenIO[q] {
						direct[name] = true
					} else {
						edges[name] = append(edges[name], fun.Sel.Name)
					}
				case *ast.Ident:
					edges[name] = append(edges[name], fun.Name)
				}
				return true
			})
		})
	}
	reaches := map[string]bool{}
	for k := range direct {
		reaches[k] = true
	}
	for changed := true; changed; {
		changed = false
		for caller, callees := range edges {
			if reaches[caller] {
				continue
			}
			for _, callee := range callees {
				if reaches[callee] {
					reaches[caller] = true
					changed = true
					break
				}
			}
		}
	}
	return reaches
}

// lockedTreeStoreIOCalls returns direct or transitive filesystem I/O calls
// made between TreeStores.mu acquisition (Lock or workcount.LockCounted) and
// the matching Unlock, or anywhere after a deferred Unlock.
func lockedTreeStoreIOCalls(fn *ast.FuncDecl, ioFuncs map[string]bool) []treeStoreIOHit {
	if len(fn.Recv.List[0].Names) == 0 {
		return nil
	}
	recv := fn.Recv.List[0].Names[0].Name
	lockExpr := recv + ".mu.Lock"
	unlockExpr := recv + ".mu.Unlock"
	muAddr := "&" + recv + ".mu"
	var out []treeStoreIOHit
	locked, deferUnlock := false, false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.GoStmt, *ast.FuncLit:
			return false
		case *ast.CallExpr:
			switch fun := node.Fun.(type) {
			case *ast.SelectorExpr:
				q := exprString(fun)
				if q == lockExpr {
					locked = true
					return true
				}
				if q == unlockExpr {
					locked = locked && deferUnlock
					return true
				}
				if q == "workcount.LockCounted" && len(node.Args) >= 2 && exprString(node.Args[1]) == muAddr {
					locked = true
					return true
				}
				if locked {
					if treeStoreForbiddenIO[q] {
						out = append(out, treeStoreIOHit{pos: node.Pos(), callee: q})
					} else if ioFuncs[fun.Sel.Name] {
						out = append(out, treeStoreIOHit{pos: node.Pos(), callee: fun.Sel.Name})
					}
				}
			case *ast.Ident:
				if locked && ioFuncs[fun.Name] {
					out = append(out, treeStoreIOHit{pos: node.Pos(), callee: fun.Name})
				}
			}
		case *ast.DeferStmt:
			if exprString(node.Call.Fun) == unlockExpr {
				deferUnlock = true
			}
		}
		return true
	})
	return out
}
