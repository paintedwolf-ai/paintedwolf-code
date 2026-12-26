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
	"path/filepath.EvalSymlinks":                         true,
	"path/filepath.Walk":                                 true,
	"path/filepath.WalkDir":                              true,
	lycaonModulePrefix + "internal/fspath.CanonicalPath": true,
}

// osSafeFuncs are pure/process/env os package functions that take a string
// argument without performing filesystem I/O. Every other path-taking os.*
// function is treated as forbidden under TreeStores.mu.
var osSafeFuncs = map[string]bool{
	"Getenv":          true,
	"LookupEnv":       true,
	"ExpandEnv":       true,
	"Setenv":          true,
	"Unsetenv":        true,
	"Expand":          true,
	"NewSyscallError": true,
}

// osHandleSafeMethods are the pure metadata accessors on *os.Root and *os.File
// that do not perform filesystem I/O. Every other method on both types is
// forbidden under TreeStores.mu.
var osHandleSafeMethods = map[string]bool{
	"Name": true,
	"Fd":   true,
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

func forbiddenIOFuncName(fn *types.Func) (string, bool) {
	if fn == nil {
		return "", false
	}
	if full := funcFullName(fn); treeStoreForbiddenFuncs[full] {
		return full, true
	}
	if fn.Pkg() == nil || fn.Pkg().Path() != "os" {
		return "", false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return "", false
	}
	if sig.Recv() != nil {
		if osHandleSafeMethods[fn.Name()] {
			return "", false
		}
		recvType := sig.Recv().Type()
		if ptr, ok := recvType.(*types.Pointer); ok {
			recvType = ptr.Elem()
		}
		if named, ok := recvType.(*types.Named); ok && named.Obj() != nil && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "os" {
			switch named.Obj().Name() {
			case "Root":
				return "(*os.Root)." + fn.Name(), true
			case "File":
				return "(*os.File)." + fn.Name(), true
			}
		}
		return "", false
	}
	if osSafeFuncs[fn.Name()] {
		return "", false
	}
	params := sig.Params()
	for i := range params.Len() {
		if basic, ok := params.At(i).Type().Underlying().(*types.Basic); ok && basic.Kind() == types.String {
			return "os." + fn.Name(), true
		}
	}
	return "", false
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
	if full, forbidden := forbiddenIOFuncName(fn); forbidden {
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

type lockWalker struct {
	pkg         *invariants.TypedPackage
	cg          *typedIOGraph
	lockExpr    string
	unlockExpr  string
	muAddr      string
	deferUnlock bool
	out         []treeStoreIOHit
}

func (w *lockWalker) inspectExpr(node ast.Node, locked bool) bool {
	if node == nil {
		return locked
	}
	ast.Inspect(node, func(n ast.Node) bool {
		switch expr := n.(type) {
		case *ast.GoStmt, *ast.FuncLit:
			return false
		case *ast.CallExpr:
			if sel, ok := expr.Fun.(*ast.SelectorExpr); ok {
				q := exprString(sel)
				if q == w.lockExpr {
					locked = true
					return true
				}
				if q == w.unlockExpr {
					locked = locked && w.deferUnlock
					return true
				}
				if q == "workcount.LockCounted" && len(expr.Args) >= 2 && exprString(expr.Args[1]) == w.muAddr {
					locked = true
					return true
				}
			}
			if !locked {
				return true
			}
			callee := callTargetFunc(w.pkg.Info, expr)
			if callee == nil {
				return true
			}
			if chain := w.cg.ioChain(callee); len(chain) > 0 {
				w.out = append(w.out, treeStoreIOHit{
					pos:    expr.Pos(),
					target: chain[len(chain)-1],
					chain:  chain,
				})
			}
		}
		return true
	})
	return locked
}

func (w *lockWalker) walkStmts(stmts []ast.Stmt, locked bool) (afterLocked bool, terminates bool) {
	for _, stmt := range stmts {
		var term bool
		locked, term = w.walkStmt(stmt, locked)
		if term {
			return locked, true
		}
	}
	return locked, false
}

func (w *lockWalker) walkStmt(stmt ast.Stmt, locked bool) (afterLocked bool, terminates bool) {
	if stmt == nil {
		return locked, false
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		return w.walkStmts(s.List, locked)
	case *ast.DeferStmt:
		if exprString(s.Call.Fun) == w.unlockExpr {
			w.deferUnlock = true
		}
		return locked, false
	case *ast.ReturnStmt:
		for _, r := range s.Results {
			locked = w.inspectExpr(r, locked)
		}
		return locked, true
	case *ast.BranchStmt:
		return locked, s.Tok == token.BREAK || s.Tok == token.CONTINUE || s.Tok == token.GOTO
	case *ast.IfStmt:
		if s.Init != nil {
			locked, _ = w.walkStmt(s.Init, locked)
		}
		locked = w.inspectExpr(s.Cond, locked)
		bodyLocked, bodyTerm := w.walkStmts(s.Body.List, locked)
		if s.Else == nil {
			if bodyTerm {
				return locked, false
			}
			return locked || bodyLocked, false
		}
		elseLocked, elseTerm := w.walkStmt(s.Else, locked)
		switch {
		case bodyTerm && elseTerm:
			return false, true
		case bodyTerm:
			return elseLocked, false
		case elseTerm:
			return bodyLocked, false
		default:
			return bodyLocked || elseLocked, false
		}
	case *ast.SwitchStmt:
		if s.Init != nil {
			locked, _ = w.walkStmt(s.Init, locked)
		}
		locked = w.inspectExpr(s.Tag, locked)
		return w.walkSwitchBody(s.Body.List, locked)
	case *ast.TypeSwitchStmt:
		if s.Init != nil {
			locked, _ = w.walkStmt(s.Init, locked)
		}
		locked, _ = w.walkStmt(s.Assign, locked)
		return w.walkSwitchBody(s.Body.List, locked)
	case *ast.SelectStmt:
		return w.walkSwitchBody(s.Body.List, locked)
	case *ast.ForStmt:
		if s.Init != nil {
			locked, _ = w.walkStmt(s.Init, locked)
		}
		locked = w.inspectExpr(s.Cond, locked)
		bodyLocked, _ := w.walkStmts(s.Body.List, locked)
		if s.Post != nil {
			bodyLocked, _ = w.walkStmt(s.Post, bodyLocked)
		}
		return locked || bodyLocked, false
	case *ast.RangeStmt:
		locked = w.inspectExpr(s.X, locked)
		bodyLocked, _ := w.walkStmts(s.Body.List, locked)
		return locked || bodyLocked, false
	case *ast.LabeledStmt:
		return w.walkStmt(s.Stmt, locked)
	case *ast.GoStmt:
		return locked, false
	default:
		return w.inspectExpr(s, locked), false
	}
}

func (w *lockWalker) walkSwitchBody(clauses []ast.Stmt, locked bool) (bool, bool) {
	hasDefault := false
	allTerm := true
	anyLocked := false
	for _, raw := range clauses {
		var body []ast.Stmt
		caseLocked := locked
		switch c := raw.(type) {
		case *ast.CaseClause:
			if len(c.List) == 0 {
				hasDefault = true
			}
			for _, expr := range c.List {
				caseLocked = w.inspectExpr(expr, caseLocked)
			}
			body = c.Body
		case *ast.CommClause:
			if c.Comm == nil {
				hasDefault = true
			} else {
				caseLocked, _ = w.walkStmt(c.Comm, caseLocked)
			}
			body = c.Body
		}
		after, term := w.walkStmts(body, caseLocked)
		if !term {
			allTerm = false
			if after {
				anyLocked = true
			}
		}
	}
	if hasDefault && allTerm {
		return false, true
	}
	if !hasDefault && locked {
		anyLocked = true
	}
	return anyLocked, false
}

func lockedTypedTreeStoreIOCalls(pkg *invariants.TypedPackage, fn *ast.FuncDecl, cg *typedIOGraph) []treeStoreIOHit {
	if len(fn.Recv.List[0].Names) == 0 {
		return nil
	}
	recv := fn.Recv.List[0].Names[0].Name
	w := &lockWalker{
		pkg:        pkg,
		cg:         cg,
		lockExpr:   recv + ".mu.Lock",
		unlockExpr: recv + ".mu.Unlock",
		muAddr:     "&" + recv + ".mu",
	}
	w.walkStmts(fn.Body.List, false)
	return w.out
}
