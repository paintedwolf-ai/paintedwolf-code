package outbox

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const outboxSetterName = "SetEventOutbox"

type setter struct {
	key       string
	pos       token.Pos
	delegates []string
}

// Every store that declares SetEventOutbox is wired by the app
// composition. Setters resolve by their declared method owner; a call
// through an interface peer resolves to the concrete store its constructor
// binds.
func everyOutboxBearingStoreIsWired(r *invariants.Run) {
	declared := map[string]setter{}
	for _, f := range r.GoFiles(invariants.Production, "internal") {
		f.Funcs(func(fn *ast.FuncDecl) {
			if fn.Name.Name == outboxSetterName && fn.Recv != nil {
				recv := invariants.ReceiverType(fn)
				entry := setter{key: f.Rel + ":" + recv + "." + outboxSetterName, pos: fn.Pos()}
				if fn.Body != nil {
					ast.Inspect(fn.Body, func(n ast.Node) bool {
						if sel := setterCall(n); sel != nil {
							entry.delegates = append(entry.delegates, setterReceiver(r, f, sel))
						}
						return true
					})
				}
				declared[f.Pkg+"."+recv] = entry
			}
		})
	}
	r.Expect(len(declared), outboxSetterName+" declarations")
	wired := map[string]bool{}
	for _, pkg := range r.TypedPackages("internal/app") {
		for i, file := range pkg.Syntax() {
			f := pkg.Files[i]
			ast.Inspect(file, func(n ast.Node) bool {
				sel := setterCall(n)
				if sel == nil {
					return true
				}
				recv := setterReceiver(r, f, sel)
				if _, ok := pkg.Info.TypeOf(sel.X).Underlying().(*types.Interface); ok {
					recv = concreteOutboxOwner(r, pkg, sel)
				}
				wired[recv] = true
				return true
			})
		}
	}
	// A wired queue can forward its outbox to an underlying store. Only
	// follow setters reached from the composition root.
	queue := sortedKeys(wired)
	for len(queue) != 0 {
		next := queue[0]
		queue = queue[1:]
		for _, recv := range declared[next].delegates {
			if !wired[recv] {
				wired[recv] = true
				queue = append(queue, recv)
			}
		}
	}
	for _, recv := range sortedKeys(declared) {
		if !wired[recv] {
			entry := declared[recv]
			r.ReportAt(entry.pos, invariants.ID{Call: "check", Finding: "violation", Key: entry.key}, "%s declares %s but the app never wires it", recv, outboxSetterName)
		}
	}
}

func setterCall(n ast.Node) *ast.SelectorExpr {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return nil
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != outboxSetterName {
		return nil
	}
	return sel
}

func setterReceiver(r *invariants.Run, f *invariants.GoFile, sel *ast.SelectorExpr) string {
	res := r.ResolveSelector(f, sel)
	if !res.IsResolved() || res.Object.Pkg == "" || res.Object.Recv == "" {
		r.Fatalf("%s: outbox method receiver is unresolved", f.Site(sel.Pos()))
	}
	return res.Object.Pkg + "." + res.Object.Recv
}

// Interface peers count only when their actual constructor binds a concrete
// store to the selected field. Merely implementing the interface is not wiring.
func concreteOutboxOwner(r *invariants.Run, pkg *invariants.TypedPackage, method *ast.SelectorExpr) string {
	field, ok := method.X.(*ast.SelectorExpr)
	if !ok {
		r.Fatalf("%s: interface outbox receiver must be a constructed peer", r.Types().Fset.Position(method.Pos()))
	}
	local, ok := field.X.(*ast.Ident)
	if !ok {
		r.Fatalf("%s: interface peer has no local constructor", r.Types().Fset.Position(field.Pos()))
	}
	initializer, initFile := outboxLocalInitializer(r, pkg, pkg.Info.Uses[local])
	call, ok := initializer.(*ast.CallExpr)
	if !ok {
		r.Fatalf("interface outbox peer does not originate in a constructor call")
	}
	if _, ok := call.Fun.(*ast.SelectorExpr); !ok {
		r.Fatalf("interface outbox constructor has no typed package owner")
	}
	res := r.ResolveCall(initFile, call)
	if !res.IsResolved() || res.Object.Pkg == "" || res.Object.Recv != "" {
		r.Fatalf("outbox constructor owner is unresolved")
	}
	ctorID := res.Object
	var owner string
	for _, source := range r.TypedPackages("internal") {
		if source.Path != ctorID.Pkg {
			continue
		}
		for _, file := range source.Syntax() {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name.Name != ctorID.Name {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					ret, ok := n.(*ast.ReturnStmt)
					if !ok {
						return true
					}
					if len(ret.Results) != 1 {
						r.Fatalf("outbox constructor return must identify one repository")
					}
					address, ok := ret.Results[0].(*ast.UnaryExpr)
					if !ok || address.Op != token.AND {
						r.Fatalf("outbox constructor must return its concrete repository")
					}
					literal, ok := address.X.(*ast.CompositeLit)
					if !ok || !types.Identical(source.Info.TypeOf(address), pkg.Info.TypeOf(call)) {
						r.Fatalf("outbox constructor repository type differs from wired peer")
					}
					var bound bool
					for _, element := range literal.Elts {
						kv, ok := element.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						key, ok := kv.Key.(*ast.Ident)
						if !ok || key.Name != field.Sel.Name {
							continue
						}
						bound = true
						value, ok := kv.Value.(*ast.Ident)
						if !ok {
							r.Fatalf("outbox peer must bind its initialized concrete store")
						}
						init, _ := outboxLocalInitializer(r, source, source.Info.Uses[value])
						concrete, ok := init.(*ast.UnaryExpr)
						if !ok || concrete.Op != token.AND {
							r.Fatalf("outbox peer concrete store is not initialized")
						}
						if _, ok := concrete.X.(*ast.CompositeLit); !ok {
							r.Fatalf("outbox peer initializer is not a concrete store")
						}
						concreteType := source.Info.TypeOf(concrete)
						if !types.AssignableTo(concreteType, pkg.Info.TypeOf(field)) {
							r.Fatalf("outbox concrete store does not implement the wired peer")
						}
						selected := types.NewMethodSet(concreteType).Lookup(nil, outboxSetterName)
						if selected == nil || selected.Obj().Pkg() == nil {
							r.Fatalf("outbox concrete store setter is unresolved")
						}
						id, _, ok := invariants.IdentityOf(selected.Obj())
						if !ok || id.Recv == "" {
							r.Fatalf("outbox concrete store setter has no declared receiver")
						}
						next := id.Pkg + "." + id.Recv
						if owner != "" && owner != next {
							r.Fatalf("outbox constructor returns different store owners")
						}
						owner = next
					}
					if !bound {
						r.Fatalf("outbox constructor does not bind the wired interface peer")
					}
					return false
				})
			}
		}
	}
	if owner == "" {
		r.Fatalf("%s: concrete outbox constructor binding missing", ctorID)
	}
	return owner
}

func outboxLocalInitializer(r *invariants.Run, pkg *invariants.TypedPackage, object types.Object) (ast.Expr, *invariants.GoFile) {
	if object == nil {
		r.Fatalf("outbox binding local is unresolved")
	}
	var initializer ast.Expr
	var initFile *invariants.GoFile
	assignments := 0
	for i, file := range pkg.Syntax() {
		f := pkg.Files[i]
		ast.Inspect(file, func(n ast.Node) bool {
			assignment, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for j, lhs := range assignment.Lhs {
				ident, ok := lhs.(*ast.Ident)
				if !ok {
					continue
				}
				if pkg.Info.Defs[ident] != object && pkg.Info.Uses[ident] != object {
					continue
				}
				assignments++
				if len(assignment.Lhs) != len(assignment.Rhs) {
					r.Fatalf("outbox binding requires an explicit initializer")
				}
				initializer = assignment.Rhs[j]
				initFile = f
			}
			return true
		})
	}
	if assignments != 1 || initializer == nil {
		r.Fatalf("outbox binding %s must have exactly one initializer, found %d", object.Name(), assignments)
	}
	return initializer, initFile
}
