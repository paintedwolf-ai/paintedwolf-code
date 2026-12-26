package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const lycaonModulePrefix = "github.com/lycaon/lycaon/"

var treeStoresLock = []invariants.Invariant{{
	Name:    "tree-stores-mu-forbids-file-io",
	Claim:   "TreeStores.mu guards in-memory store maps only: no filesystem call may execute while it is held, directly, through interface dispatch, or across packages, so an unresponsive volume cannot stall other projects.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/sourcecatalog", "TreeStores.mu")},
	Check: func(r *invariants.Run) {
		checkTypeMuForbidsFileIO(r, "TreeStores")
	},
}, {
	Name:    "navigation-resources-mu-forbids-file-io",
	Claim:   "navigationResources.mu guards descriptor state only: no filesystem call may execute while it is held, so Detach under TreeStores.mu and Drain never stall on a hung folder open.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/sourcecatalog", "navigationResources.mu")},
	Check: func(r *invariants.Run) {
		checkTypeMuForbidsFileIO(r, "navigationResources")
	},
}, {
	Name:    "root-physical-dir-single-owner",
	Claim:   "PhysicalDir is stored only inside rootPlaces: no struct field, map, slice, or package variable outside rootPlaces may hold a copy of PhysicalDir.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/sourcecatalog", "rootPlaces"), invariants.Decl("internal/sourcecatalog", "PhysicalDir")},
	Check: func(r *invariants.Run) {
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			checkPhysicalDirSingleOwner(r, pkg)
		}
	},
}}

func checkTypeMuForbidsFileIO(r *invariants.Run, typeName string) {
	pkg := r.TypedPackage("internal/sourcecatalog")
	if pkg == nil {
		return
	}
	cg := newTypedIOGraph(r)
	cg.indexPackage(pkg)
	for _, f := range pkg.Files {
		if f.IsTest {
			continue
		}
		f.Funcs(func(fn *ast.FuncDecl) {
			if fn.Recv == nil || fn.Body == nil {
				return
			}
			if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); !ok || invariants.TypeName(star) != typeName {
				return
			}
			for _, hit := range lockedTypedTreeStoreIOCalls(pkg, fn, cg) {
				r.ReportAt(hit.pos, f.Rel+":"+fn.Name.Name+":"+hit.target, "%s reaches %s (filesystem I/O) while %s.mu is held via %s", fn.Name.Name, hit.target, typeName, strings.Join(hit.chain, " -> "))
			}
		})
	}
}

func checkPhysicalDirSingleOwner(r *invariants.Run, pkg *invariants.TypedPackage) {
	for _, f := range pkg.Files {
		if f.IsTest {
			continue
		}
		for _, decl := range f.Syntax().Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name.Name == "rootPlaces" || s.Name.Name == "PhysicalDir" {
						continue
					}
					if st, ok := s.Type.(*ast.StructType); ok && st.Fields != nil {
						for _, field := range st.Fields.List {
							if typeStoresPhysicalDir(pkg.Info.TypeOf(field.Type)) {
								fieldName := "<embedded>"
								if len(field.Names) > 0 {
									fieldName = field.Names[0].Name
								}
								r.ReportAt(field.Pos(), f.Rel+":"+s.Name.Name+"."+fieldName, "%s.%s stores PhysicalDir outside rootPlaces", s.Name.Name, fieldName)
							}
						}
						continue
					}
					if typeStoresPhysicalDir(pkg.Info.TypeOf(s.Type)) {
						r.ReportAt(s.Pos(), f.Rel+":"+s.Name.Name, "type %s stores PhysicalDir outside rootPlaces", s.Name.Name)
					}
				case *ast.ValueSpec:
					if gen.Tok != token.VAR {
						continue
					}
					for _, name := range s.Names {
						if obj := pkg.Info.Defs[name]; obj != nil && typeStoresPhysicalDir(obj.Type()) {
							r.ReportAt(name.Pos(), f.Rel+":"+name.Name, "var %s stores PhysicalDir outside rootPlaces", name.Name)
						}
					}
				}
			}
		}
	}
}

func typeStoresPhysicalDir(t types.Type) bool {
	if t == nil {
		return false
	}
	if named, ok := t.(*types.Named); ok {
		obj := named.Obj()
		if obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == lycaonModulePrefix+"internal/sourcecatalog" && obj.Name() == "PhysicalDir" {
			return true
		}
		return false
	}
	switch u := t.(type) {
	case *types.Alias:
		return typeStoresPhysicalDir(types.Unalias(u))
	case *types.Pointer:
		return typeStoresPhysicalDir(u.Elem())
	case *types.Slice:
		return typeStoresPhysicalDir(u.Elem())
	case *types.Array:
		return typeStoresPhysicalDir(u.Elem())
	case *types.Map:
		return typeStoresPhysicalDir(u.Key()) || typeStoresPhysicalDir(u.Elem())
	case *types.Chan:
		return typeStoresPhysicalDir(u.Elem())
	case *types.Struct:
		for i := range u.NumFields() {
			if typeStoresPhysicalDir(u.Field(i).Type()) {
				return true
			}
		}
	}
	return false
}

type treeStoreIOHit struct {
	pos    token.Pos
	target string
	chain  []string
}

var treeStoreForbiddenFuncs = map[string]bool{
	"path/filepath.EvalSymlinks": true,
	"path/filepath.Walk":         true,
	"path/filepath.WalkDir":      true,
	"os.Lstat":                   true,
	"os.Mkdir":                   true,
	"os.MkdirAll":                true,
	"os.Open":                    true,
	"os.OpenFile":                true,
	"os.OpenRoot":                true,
	"os.ReadDir":                 true,
	"os.ReadFile":                true,
	"os.Readlink":                true,
	"os.Remove":                  true,
	"os.RemoveAll":               true,
	"os.Rename":                  true,
	"os.Stat":                    true,
	"os.WriteFile":               true,
	lycaonModulePrefix + "internal/fspath.CanonicalPath": true,
}

type funcBody struct {
	pkg  *invariants.TypedPackage
	decl *ast.FuncDecl
}

type typedIOGraph struct {
	run     *invariants.Run
	pkgs    map[string]*invariants.TypedPackage
	bodies  map[*types.Func]funcBody
	ifaces  map[*types.Func][]*types.Func
	memo    map[*types.Func][]string
	inStack map[*types.Func]bool
}

func newTypedIOGraph(r *invariants.Run) *typedIOGraph {
	return &typedIOGraph{
		run:     r,
		pkgs:    map[string]*invariants.TypedPackage{},
		bodies:  map[*types.Func]funcBody{},
		ifaces:  map[*types.Func][]*types.Func{},
		memo:    map[*types.Func][]string{},
		inStack: map[*types.Func]bool{},
	}
}

func (g *typedIOGraph) loadPackage(pkgPath string) *invariants.TypedPackage {
	if p, ok := g.pkgs[pkgPath]; ok {
		return p
	}
	if !strings.HasPrefix(pkgPath, lycaonModulePrefix) {
		g.pkgs[pkgPath] = nil
		return nil
	}
	rel := strings.TrimPrefix(pkgPath, lycaonModulePrefix)
	p := g.run.TypedPackage(rel)
	g.pkgs[pkgPath] = p
	if p != nil {
		g.indexPackage(p)
	}
	return p
}

func (g *typedIOGraph) indexPackage(pkg *invariants.TypedPackage) {
	if pkg == nil {
		return
	}
	g.pkgs[pkg.Path] = pkg
	var concreteMethods []*types.Func
	var namedIfaces []*types.Interface
	for _, f := range pkg.Files {
		if f.IsTest {
			continue
		}
		f.Funcs(func(fn *ast.FuncDecl) {
			if fn.Body == nil {
				return
			}
			obj, ok := pkg.Info.Defs[fn.Name].(*types.Func)
			if !ok || obj == nil {
				return
			}
			g.bodies[obj] = funcBody{pkg: pkg, decl: fn}
			if fn.Recv != nil {
				concreteMethods = append(concreteMethods, obj)
			}
		})
	}
	scope := pkg.Types.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		if iface, ok := tn.Type().Underlying().(*types.Interface); ok {
			namedIfaces = append(namedIfaces, iface)
		}
	}
	for _, iface := range namedIfaces {
		for i := range iface.NumMethods() {
			im := iface.Method(i)
			for _, cm := range concreteMethods {
				if cm.Name() != im.Name() {
					continue
				}
				recv := cm.Signature().Recv()
				if recv != nil && types.Implements(recv.Type(), iface) {
					g.ifaces[im] = append(g.ifaces[im], cm)
				}
			}
		}
	}
}

func funcFullName(fn *types.Func) string {
	if fn == nil {
		return ""
	}
	if fn.Pkg() == nil {
		return fn.Name()
	}
	return fn.Pkg().Path() + "." + fn.Name()
}

func callTargetFunc(info *types.Info, call *ast.CallExpr) *types.Func {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		if fn, ok := info.Uses[fun.Sel].(*types.Func); ok {
			return fn
		}
	case *ast.Ident:
		if fn, ok := info.Uses[fun].(*types.Func); ok {
			return fn
		}
	}
	return nil
}

// ioChain returns the shortest discovered call chain from fn to a forbidden
// filesystem call, or nil if none is reachable synchronously.
func (g *typedIOGraph) ioChain(fn *types.Func) []string {
	if fn == nil {
		return nil
	}
	full := funcFullName(fn)
	if treeStoreForbiddenFuncs[full] {
		return []string{full}
	}
	if chain, ok := g.memo[fn]; ok {
		return chain
	}
	if g.inStack[fn] {
		return nil
	}
	g.inStack[fn] = true
	defer delete(g.inStack, fn)

	if fn.Pkg() != nil {
		g.loadPackage(fn.Pkg().Path())
	}

	if impls := g.ifaces[fn]; len(impls) > 0 {
		for _, impl := range impls {
			if sub := g.ioChain(impl); len(sub) > 0 {
				chain := append([]string{fn.Name()}, sub...)
				g.memo[fn] = chain
				return chain
			}
		}
		g.memo[fn] = nil
		return nil
	}

	body, ok := g.bodies[fn]
	if !ok {
		g.memo[fn] = nil
		return nil
	}

	var found []string
	ast.Inspect(body.decl.Body, func(n ast.Node) bool {
		if len(found) > 0 {
			return false
		}
		switch node := n.(type) {
		case *ast.GoStmt, *ast.FuncLit:
			return false
		case *ast.CallExpr:
			callee := callTargetFunc(body.pkg.Info, node)
			if callee == nil {
				return true
			}
			if sub := g.ioChain(callee); len(sub) > 0 {
				found = append([]string{fn.Name()}, sub...)
				return false
			}
		}
		return true
	})
	g.memo[fn] = found
	return found
}

func lockedTypedTreeStoreIOCalls(pkg *invariants.TypedPackage, fn *ast.FuncDecl, cg *typedIOGraph) []treeStoreIOHit {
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
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
				q := exprString(sel)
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
			}
			if !locked {
				return true
			}
			callee := callTargetFunc(pkg.Info, node)
			if callee == nil {
				return true
			}
			if chain := cg.ioChain(callee); len(chain) > 0 {
				out = append(out, treeStoreIOHit{
					pos:    node.Pos(),
					target: chain[len(chain)-1],
					chain:  chain,
				})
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
