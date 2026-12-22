package forbiddencalls

import (
	"go/ast"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var recordWriteEffects = []invariants.Invariant{{
	Name: "record-write-services-stay-within-effect-class",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/recordrelations", "All"),
	},
	Check: checkRecordWriteServiceEffects,
}}

func checkRecordWriteServiceEffects(r *invariants.Run) {
	prog := r.Types()
	checked := 0
	for _, rel := range recordrelations.All() {
		if rel.Write == nil {
			continue
		}
		checked++
		CheckServiceEffectClass(r, prog, string(rel.Name), rel.Write.Service, rel.Write.Effect)
	}
	r.Expect(checked, "writable record relations checked for effect-class confinement")
}

// effectOpKey uniquely identifies a resolved Go function or method without
// package-fragment or name-prefix heuristics.
type effectOpKey struct {
	pkg  string
	recv string // "" for package-level functions; named type name (e.g. "Client", "Dialer") for methods
	name string
}

func effectSinkTable(module string) map[effectOpKey]recordrelations.EffectClass {
	return map[effectOpKey]recordrelations.EffectClass{
		// Workspace write operations (exact resolved symbols; pure os helpers like os.Getenv/os.Stat are excluded).
		{pkg: "os", name: "WriteFile"}:                       recordrelations.EffectWorkspace,
		{pkg: "os", name: "Rename"}:                          recordrelations.EffectWorkspace,
		{pkg: "os", name: "Remove"}:                          recordrelations.EffectWorkspace,
		{pkg: "os", name: "RemoveAll"}:                       recordrelations.EffectWorkspace,
		{pkg: "os", name: "Mkdir"}:                           recordrelations.EffectWorkspace,
		{pkg: "os", name: "MkdirAll"}:                        recordrelations.EffectWorkspace,
		{pkg: "os", name: "Create"}:                          recordrelations.EffectWorkspace,
		{pkg: "os", name: "CreateTemp"}:                      recordrelations.EffectWorkspace,
		{pkg: "os", name: "OpenFile"}:                        recordrelations.EffectWorkspace,
		{pkg: "os", name: "Symlink"}:                         recordrelations.EffectWorkspace,
		{pkg: "os", name: "Link"}:                            recordrelations.EffectWorkspace,
		{pkg: "os", name: "Chmod"}:                           recordrelations.EffectWorkspace,
		{pkg: "os", name: "Chown"}:                           recordrelations.EffectWorkspace,
		{pkg: "os", name: "Truncate"}:                        recordrelations.EffectWorkspace,
		{pkg: module + "/internal/fseffect", name: "Replace"}:   recordrelations.EffectWorkspace,
		{pkg: module + "/internal/fseffect", name: "WriteFile"}: recordrelations.EffectWorkspace,
		{pkg: module + "/internal/fseffect", name: "Remove"}:    recordrelations.EffectWorkspace,
		{pkg: module + "/internal/fseffect", name: "RemoveAll"}: recordrelations.EffectWorkspace,
		{pkg: module + "/internal/fseffect", name: "MkdirAll"}:  recordrelations.EffectWorkspace,

		// Egress operations (exact resolved symbols; pure net/http helpers like StatusText/NewRequest are excluded).
		{pkg: "net/http", name: "Get"}:                                   recordrelations.EffectEgress,
		{pkg: "net/http", name: "Post"}:                                  recordrelations.EffectEgress,
		{pkg: "net/http", name: "PostForm"}:                              recordrelations.EffectEgress,
		{pkg: "net/http", name: "Head"}:                                  recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Client", name: "Do"}:                    recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Client", name: "Get"}:                   recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Client", name: "Post"}:                  recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Client", name: "PostForm"}:              recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Client", name: "Head"}:                  recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Transport", name: "RoundTrip"}:          recordrelations.EffectEgress,
		{pkg: "net/http", recv: "RoundTripper", name: "RoundTrip"}:       recordrelations.EffectEgress,
		{pkg: "net", name: "Dial"}:                                       recordrelations.EffectEgress,
		{pkg: "net", name: "DialTimeout"}:                                recordrelations.EffectEgress,
		{pkg: "net", name: "DialIP"}:                                     recordrelations.EffectEgress,
		{pkg: "net", name: "DialTCP"}:                                    recordrelations.EffectEgress,
		{pkg: "net", name: "DialUDP"}:                                    recordrelations.EffectEgress,
		{pkg: "net", recv: "Dialer", name: "Dial"}:                       recordrelations.EffectEgress,
		{pkg: "net", recv: "Dialer", name: "DialContext"}:                recordrelations.EffectEgress,
		{pkg: module + "/internal/httpaction", name: "Do"}:               recordrelations.EffectEgress,
		{pkg: module + "/internal/egress", name: "PinnedTransport"}:      recordrelations.EffectEgress,
		{pkg: module + "/internal/httpclient", name: "Bounded"}:          recordrelations.EffectEgress,
		{pkg: module + "/internal/httpclient", name: "Streaming"}:        recordrelations.EffectEgress,
		{pkg: module + "/internal/httpclient", name: "Download"}:         recordrelations.EffectEgress,

		// Credential operations (exact resolved symbols).
		{pkg: module + "/internal/secretcap", name: "Resolve"}:          recordrelations.EffectCredential,
		{pkg: module + "/internal/secretcap", recv: "Vault", name: "Get"}: recordrelations.EffectCredential,
		{pkg: module + "/internal/secrets", name: "Resolve"}:            recordrelations.EffectCredential,
	}
}

// CheckServiceEffectClass verifies that the type-checked call graph rooted at
// service reaches no side-effect sink outside effect, accounting for direct
// calls, function values, and interface dispatch.
func CheckServiceEffectClass(
	r *invariants.Run,
	prog *invariants.Program,
	relName string,
	service string,
	effect recordrelations.EffectClass,
) {
	rootFn, ok := resolveQualifiedFunc(prog, service)
	if !ok {
		r.Report("record relation %s declares write service %q, which was not found in the type-checked program", relName, service)
		return
	}
	module := r.Go().Module
	sinks := effectSinkTable(module)
	funcBodies := indexFuncDecls(prog)
	namedTypes := indexNamedTypes(prog)

	visited := map[*types.Func]bool{}
	var walk func(fn *types.Func, chain []string)

	checkFuncRef := func(pos ast.Node, callee *types.Func, chain []string) {
		if callee == nil {
			return
		}
		if sinkClass, isSink := lookupEffectSink(sinks, callee); isSink && sinkClass != effect {
			r.ReportAt(pos.Pos(), "record write service %s (relation %s, effect %s) reaches %s operation %s via %s",
				service, relName, effect, sinkClass, formatFunc(callee), strings.Join(chain, " -> "))
			return
		}
		if callee.Pkg() != nil && strings.HasPrefix(callee.Pkg().Path(), module+"/") {
			walk(callee, append(chain, formatFunc(callee)))
		}
	}

	walk = func(fn *types.Func, chain []string) {
		if fn == nil || visited[fn] {
			return
		}
		visited[fn] = true
		decl, hasBody := funcBodies[fn]
		if !hasBody || decl.body == nil {
			return
		}
		ast.Inspect(decl.body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				callee, iface, methodName, resolved := resolveCallTarget(decl.pkg.Info, node.Fun)
				if callee != nil {
					checkFuncRef(node, callee, chain)
				}
				if iface != nil && methodName != "" {
					// Check interface method itself as a sink (e.g. net/http.RoundTripper.RoundTrip)
					// and expand all concrete in-module implementations.
					for _, impl := range concreteImplementations(namedTypes, iface, methodName) {
						checkFuncRef(node, impl, chain)
					}
				}
				if !resolved {
					r.ReportAt(node.Pos(), "record write service %s (relation %s) contains unresolved call expression via %s",
						service, relName, strings.Join(chain, " -> "))
				}
			case *ast.Ident:
				// Function values referenced as arguments, struct fields or variables.
				if usedFn, ok := decl.pkg.Info.Uses[node].(*types.Func); ok && usedFn != nil {
					checkFuncRef(node, usedFn, chain)
				}
			}
			return true
		})
	}
	walk(rootFn, []string{formatFunc(rootFn)})
}

type funcDeclInfo struct {
	pkg  *invariants.TypedPackage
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
					out[obj] = funcDeclInfo{pkg: pkg, body: fd.Body}
				}
			}
		}
	}
	return out
}

func indexNamedTypes(prog *invariants.Program) []*types.Named {
	var out []*types.Named
	for _, path := range prog.Order {
		pkg := prog.Packages[path]
		if pkg == nil || pkg.Types == nil {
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

func resolveCallTarget(info *types.Info, expr ast.Expr) (*types.Func, *types.Interface, string, bool) {
	if tv, ok := info.Types[expr]; ok && tv.IsType() {
		// Type conversion (for example string(b) or int64(x)).
		return nil, nil, "", true
	}
	switch e := expr.(type) {
	case *ast.Ident:
		switch obj := info.Uses[e].(type) {
		case *types.Func:
			return obj, nil, "", true
		case *types.Builtin:
			return nil, nil, "", true
		case *types.Var:
			// Function-typed variable or parameter (its assigned values are
			// walked via Ident Uses in the enclosing call graph).
			if _, isSig := obj.Type().Underlying().(*types.Signature); isSig {
				return nil, nil, "", true
			}
		}
	case *ast.SelectorExpr:
		if sel, ok := info.Selections[e]; ok {
			if fn, ok := sel.Obj().(*types.Func); ok {
				if iface, isIface := sel.Recv().Underlying().(*types.Interface); isIface {
					return fn, iface, fn.Name(), true
				}
				return fn, nil, "", true
			}
			// Function-typed struct field.
			if _, isSig := sel.Type().Underlying().(*types.Signature); isSig {
				return nil, nil, "", true
			}
		}
		if fn, ok := info.Uses[e.Sel].(*types.Func); ok {
			return fn, nil, "", true
		}
	case *ast.FuncLit:
		return nil, nil, "", true
	case *ast.IndexExpr:
		return resolveCallTarget(info, e.X)
	case *ast.IndexListExpr:
		return resolveCallTarget(info, e.X)
	case *ast.ParenExpr:
		return resolveCallTarget(info, e.X)
	}
	return nil, nil, "", false
}

func lookupEffectSink(sinks map[effectOpKey]recordrelations.EffectClass, fn *types.Func) (recordrelations.EffectClass, bool) {
	if fn == nil || fn.Pkg() == nil {
		return "", false
	}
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
	cls, ok := sinks[key]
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
