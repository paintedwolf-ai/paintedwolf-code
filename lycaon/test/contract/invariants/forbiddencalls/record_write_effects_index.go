package forbiddencalls

import (
	"go/ast"
	"go/types"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

func unwrapExpr(expr ast.Expr) ast.Expr {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		default:
			return expr
		}
	}
}

type funcDeclInfo struct {
	pkg  *invariants.TypedPackage
	decl *ast.FuncDecl
	body *ast.BlockStmt
}

func indexFuncDecls(prog *invariants.Program) map[*types.Func]funcDeclInfo {
	out := map[*types.Func]funcDeclInfo{}
	for _, path := range prog.Order {
		pkg := prog.Packages[path]
		for _, f := range pkg.Syntax() {
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Name == nil {
					continue
				}
				if obj, ok := pkg.Info.Defs[fd.Name].(*types.Func); ok && obj != nil {
					out[obj] = funcDeclInfo{pkg: pkg, decl: fd, body: fd.Body}
				}
			}
		}
	}
	return out
}

// cancelsContext reports a function that only ends a context.
func cancelsContext(v *types.Var) bool {
	named, ok := types.Unalias(v.Type()).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "context" &&
		(named.Obj().Name() == "CancelFunc" || named.Obj().Name() == "CancelCauseFunc")
}

// indexFieldFuncTargets collects all concrete function values assigned to
// function-typed struct fields across the program (both composite literals and
// field assignments), through a local variable or a copy of another field too.
func indexFieldFuncTargets(prog *invariants.Program, locals map[*types.Var][]callableTarget) map[*types.Var][]callableTarget {
	out := map[*types.Var][]callableTarget{}
	copies := map[*types.Var][]*types.Var{}
	recordTarget := func(pkg *invariants.TypedPackage, fieldVar *types.Var, rhs ast.Expr) {
		if fieldVar == nil {
			return
		}
		if _, isSig := fieldVar.Type().Underlying().(*types.Signature); !isSig {
			return
		}
		switch e := unwrapExpr(rhs).(type) {
		case *ast.Ident:
			if e.Name == "nil" {
				return
			}
			if fn, ok := pkg.Info.Uses[e].(*types.Func); ok {
				out[fieldVar] = append(out[fieldVar], callableTarget{fn: fn})
				return
			}
			if v, ok := pkg.Info.Uses[e].(*types.Var); ok && len(locals[v]) > 0 {
				out[fieldVar] = append(out[fieldVar], locals[v]...)
				return
			}
		case *ast.SelectorExpr:
			if sel, ok := pkg.Info.Selections[e]; ok {
				if from, ok := sel.Obj().(*types.Var); ok && from.IsField() {
					copies[fieldVar] = append(copies[fieldVar], from)
					return
				}
				if fn, ok := sel.Obj().(*types.Func); ok {
					out[fieldVar] = append(out[fieldVar], callableTarget{fn: fn})
					return
				}
			}
			if fn, ok := pkg.Info.Uses[e.Sel].(*types.Func); ok {
				out[fieldVar] = append(out[fieldVar], callableTarget{fn: fn})
				return
			}
		case *ast.FuncLit:
			out[fieldVar] = append(out[fieldVar], callableTarget{lit: e, litPkg: pkg, env: capturedFuncs(pkg, e, locals)})
			return
		}
		out[fieldVar] = append(out[fieldVar], callableTarget{unproved: true})
	}

	for _, path := range prog.Order {
		pkg := prog.Packages[path]
		for _, f := range pkg.Syntax() {
			ast.Inspect(f, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					for _, elt := range node.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						keyID, ok := kv.Key.(*ast.Ident)
						if !ok {
							continue
						}
						if fv, ok := pkg.Info.Uses[keyID].(*types.Var); ok && fv.IsField() {
							recordTarget(pkg, fv, kv.Value)
						}
					}
				case *ast.AssignStmt:
					for i := 0; i < len(node.Lhs) && i < len(node.Rhs); i++ {
						selExpr, ok := node.Lhs[i].(*ast.SelectorExpr)
						if !ok {
							continue
						}
						if sel, ok := pkg.Info.Selections[selExpr]; ok {
							if fv, ok := sel.Obj().(*types.Var); ok && fv.IsField() {
								recordTarget(pkg, fv, node.Rhs[i])
							}
						}
					}
				}
				return true
			})
		}
	}
	return withCopiedFields(out, copies)
}

// withCopiedFields gives each field the targets of the fields it is copied from.
func withCopiedFields(direct map[*types.Var][]callableTarget, copies map[*types.Var][]*types.Var) map[*types.Var][]callableTarget {
	out := make(map[*types.Var][]callableTarget, len(direct))
	for field, targets := range direct {
		out[field] = targets
	}
	for field := range copies {
		seen := map[*types.Var]bool{field: true}
		targets := append([]callableTarget(nil), direct[field]...)
		for next := slices.Clone(copies[field]); len(next) > 0; next = next[1:] {
			from := next[0]
			if seen[from] {
				continue
			}
			seen[from] = true
			targets = append(targets, direct[from]...)
			next = append(next, copies[from]...)
			if len(direct[from]) == 0 && len(copies[from]) == 0 {
				targets = append(targets, callableTarget{unproved: true})
			}
		}
		out[field] = targets
	}
	return out
}

// capturedFuncs binds the function variables that lit uses from outside itself.
func capturedFuncs(pkg *invariants.TypedPackage, lit *ast.FuncLit, locals map[*types.Var][]callableTarget) map[*types.Var][]callableTarget {
	env := map[*types.Var][]callableTarget{}
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		name, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if v, ok := pkg.Info.Uses[name].(*types.Var); ok && (v.Pos() < lit.Pos() || v.Pos() >= lit.End()) && len(locals[v]) > 0 {
			env[v] = locals[v]
		}
		return true
	})
	return env
}

// onceArgument returns the function that sync.OnceFunc, OnceValue or OnceValues
// runs, and any other value as it is.
func onceArgument(pkg *invariants.TypedPackage, value ast.Expr) ast.Expr {
	call, ok := value.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return value
	}
	fun, ok := unwrapExpr(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return value
	}
	callee, ok := pkg.Info.Uses[fun.Sel].(*types.Func)
	if !ok || callee.Pkg() == nil || callee.Pkg().Path() != "sync" {
		return value
	}
	switch callee.Name() {
	case "OnceFunc", "OnceValue", "OnceValues":
		return call.Args[0]
	}
	return value
}

// indexLocalFuncs collects the function literals and declared functions assigned
// to variables. A parameter, or a variable that also takes anything else, is
// unproved.
func indexLocalFuncs(prog *invariants.Program) map[*types.Var][]callableTarget {
	out := map[*types.Var][]callableTarget{}
	record := func(pkg *invariants.TypedPackage, name *ast.Ident, value ast.Expr) {
		v, ok := pkg.Info.ObjectOf(name).(*types.Var)
		if !ok {
			return
		}
		if _, isFunc := v.Type().Underlying().(*types.Signature); !isFunc {
			return
		}
		target := callableTarget{unproved: true}
		switch e := unwrapExpr(onceArgument(pkg, value)).(type) {
		case *ast.FuncLit:
			target = callableTarget{lit: e, litPkg: pkg}
		case *ast.Ident:
			if fn, ok := pkg.Info.Uses[e].(*types.Func); ok {
				target = callableTarget{fn: fn}
			}
		}
		out[v] = append(out[v], target)
	}
	for _, path := range prog.Order {
		pkg := prog.Packages[path]
		for _, f := range pkg.Syntax() {
			ast.Inspect(f, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.AssignStmt:
					for i, lhs := range node.Lhs {
						if name, ok := lhs.(*ast.Ident); ok {
							if len(node.Rhs) == len(node.Lhs) {
								record(pkg, name, node.Rhs[i])
							} else {
								record(pkg, name, node.Rhs[0])
							}
						}
					}
				case *ast.ValueSpec:
					for i, name := range node.Names {
						if i < len(node.Values) {
							record(pkg, name, node.Values[i])
						}
					}
				case *ast.FuncType:
					for _, param := range node.Params.List {
						for _, name := range param.Names {
							record(pkg, name, nil)
						}
					}
				}
				return true
			})
		}
	}
	for _, targets := range out {
		for i := range targets {
			if targets[i].lit != nil {
				targets[i].env = capturedFuncs(targets[i].litPkg, targets[i].lit, out)
			}
		}
	}
	return out
}

// isTestSupport reports a package that imports testing. Only tests link it, so
// its types never stand behind an interface of a running host.
func isTestSupport(pkg *invariants.TypedPackage) bool {
	return slices.ContainsFunc(pkg.Types.Imports(), func(imported *types.Package) bool { return imported.Path() == "testing" })
}

func indexNamedTypes(prog *invariants.Program) []*types.Named {
	var out []*types.Named
	for _, path := range prog.Order {
		pkg := prog.Packages[path]
		if pkg == nil || pkg.Types == nil || isTestSupport(pkg) {
			continue
		}
		scope := pkg.Types.Scope()
		for _, name := range scope.Names() {
			tn, ok := scope.Lookup(name).(*types.TypeName)
			if !ok {
				continue
			}
			if named, ok := tn.Type().(*types.Named); ok {
				if _, isIface := named.Underlying().(*types.Interface); !isIface {
					out = append(out, named)
				}
			}
		}
	}
	return out
}

func concreteImplementations(namedTypes []*types.Named, iface *types.Interface, methodName string) []*types.Func {
	if iface == nil || iface.NumMethods() == 0 {
		return nil
	}
	var out []*types.Func
	for _, named := range namedTypes {
		var target types.Type
		if types.Implements(named, iface) {
			target = named
		} else if ptr := types.NewPointer(named); types.Implements(ptr, iface) {
			target = ptr
		} else {
			continue
		}
		obj, _, _ := types.LookupFieldOrMethod(target, true, named.Obj().Pkg(), methodName)
		if fn, ok := obj.(*types.Func); ok && fn != nil {
			out = append(out, fn)
		}
	}
	return out
}

// indexExternalTypes collects the exported types of the packages outside the
// module that the program imports.
func indexExternalTypes(prog *invariants.Program) []*types.Named {
	seen := map[*types.Package]bool{}
	var out []*types.Named
	for _, path := range prog.Order {
		pkg := prog.Packages[path]
		if pkg == nil || pkg.Types == nil {
			continue
		}
		for _, imported := range pkg.Types.Imports() {
			if seen[imported] || prog.Packages[imported.Path()] != nil {
				continue
			}
			seen[imported] = true
			for _, name := range imported.Scope().Names() {
				if tn, ok := imported.Scope().Lookup(name).(*types.TypeName); ok && tn.Exported() {
					if named, ok := tn.Type().(*types.Named); ok && !types.IsInterface(named) {
						out = append(out, named)
					}
				}
			}
		}
	}
	return out
}

// onlyPureTypesImplement reports an interface that the module declares and never
// implements, such as one for *sql.Row and *sql.Rows, when every imported type
// that fits it comes from a pure package. An unexported type of another package
// stays unseen.
func (x *effectIndex) onlyPureTypesImplement(method *types.Func, iface *types.Interface) bool {
	if method.Pkg() == nil || x.prog.Packages[method.Pkg().Path()] == nil {
		return false
	}
	fitting := concreteImplementations(x.externalTypes, iface, method.Name())
	return len(fitting) > 0 && !slices.ContainsFunc(fitting, func(fn *types.Func) bool {
		return fn.Pkg() == nil || !pureExternalPackages[fn.Pkg().Path()]
	})
}

// resolveQualifiedFunc resolves "pkg/path.Func" or "pkg/path.(*Type).Method" or
// "pkg/path.Type.Method" against prog.
func resolveQualifiedFunc(prog *invariants.Program, qualified string) (*types.Func, bool) {
	slash := strings.LastIndex(qualified, "/")
	dot := strings.Index(qualified[slash+1:], ".")
	if dot < 0 {
		return nil, false
	}
	dot += slash + 1
	pkgPath := qualified[:dot]
	sym := qualified[dot+1:]
	tp, ok := prog.Packages[pkgPath]
	if !ok || tp == nil || tp.Types == nil {
		return nil, false
	}
	scope := tp.Types.Scope()
	if !strings.Contains(sym, ".") {
		fn, ok := scope.Lookup(sym).(*types.Func)
		return fn, ok && fn != nil
	}
	recvRaw, methodName, ok := strings.Cut(sym, ".")
	if !ok {
		return nil, false
	}
	recvName := strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(recvRaw, "("), ")"), "*")
	tn, ok := scope.Lookup(recvName).(*types.TypeName)
	if !ok || tn == nil {
		return nil, false
	}
	named, ok := tn.Type().(*types.Named)
	if !ok {
		return nil, false
	}
	for i := range named.NumMethods() {
		m := named.Method(i)
		if m.Name() == methodName {
			return m, true
		}
	}
	return nil, false
}

func isPureExternalOp(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	return pureExternalOps[funcOpKey(fn)]
}

func funcOpKey(fn *types.Func) effectOpKey {
	key := effectOpKey{
		pkg:  fn.Pkg().Path(),
		name: fn.Name(),
	}
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		recvType := sig.Recv().Type()
		if ptr, ok := recvType.(*types.Pointer); ok {
			recvType = ptr.Elem()
		}
		if named, ok := recvType.(*types.Named); ok && named.Obj() != nil {
			key.recv = named.Obj().Name()
		}
	}
	return key
}

func lookupEffectSink(sinks map[effectOpKey]recordrelations.EffectClass, fn *types.Func) (recordrelations.EffectClass, bool) {
	if fn == nil || fn.Pkg() == nil {
		return "", false
	}
	cls, ok := sinks[funcOpKey(fn)]
	return cls, ok
}

func formatFunc(fn *types.Func) string {
	if fn == nil {
		return "<nil>"
	}
	if fn.Pkg() == nil {
		return fn.Name()
	}
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		return fn.Pkg().Path() + ".(" + types.TypeString(sig.Recv().Type(), func(p *types.Package) string { return "" }) + ")." + fn.Name()
	}
	return fn.Pkg().Path() + "." + fn.Name()
}
