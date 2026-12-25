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
					r.ReportAt(hit.pos, f.Rel+":"+fn.Name.Name+":"+hit.callee, "%s calls %s (filesystem I/O) while TreeStores.mu is held", fn.Name.Name, hit.callee)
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

func sourceCatalogFuncKey(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return invariants.TypeName(fn.Recv.List[0].Type) + "." + fn.Name.Name
}

// sourceCatalogIOFuncs returns the set of qualified function/method keys in
// internal/sourcecatalog that reach a forbidden filesystem call synchronously.
func sourceCatalogIOFuncs(files []*invariants.GoFile) map[string]bool {
	direct := map[string]bool{}
	edges := map[string][]string{}
	for _, f := range files {
		f.Funcs(func(fn *ast.FuncDecl) {
			if fn.Body == nil {
				return
			}
			key := sourceCatalogFuncKey(fn)
			recvName, recvType := "", ""
			if fn.Recv != nil && len(fn.Recv.List) > 0 {
				recvType = invariants.TypeName(fn.Recv.List[0].Type)
				if len(fn.Recv.List[0].Names) > 0 {
					recvName = fn.Recv.List[0].Names[0].Name
				}
			}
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
						direct[key] = true
						return true
					}
					x := exprString(fun.X)
					if recvName != "" && x == recvName {
						edges[key] = append(edges[key], recvType+"."+fun.Sel.Name)
					} else if recvName != "" && x == recvName+".places" {
						edges[key] = append(edges[key], "rootPlaces."+fun.Sel.Name)
					} else if x == "places" {
						edges[key] = append(edges[key], "rootPlaces."+fun.Sel.Name)
					} else if x == "core" {
						edges[key] = append(edges[key], "storeCore."+fun.Sel.Name)
					}
				case *ast.Ident:
					edges[key] = append(edges[key], fun.Name)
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
						return true
					}
					x := exprString(fun.X)
					var target string
					switch x {
					case recv:
						target = "TreeStores." + fun.Sel.Name
					case recv + ".places", "places":
						target = "rootPlaces." + fun.Sel.Name
					case "core":
						target = "storeCore." + fun.Sel.Name
					}
					if target != "" && ioFuncs[target] {
						out = append(out, treeStoreIOHit{pos: node.Pos(), callee: target})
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
