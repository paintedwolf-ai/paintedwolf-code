package failclosed

import (
	"go/ast"
	"go/types"
	"slices"

	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// storeProgram is the product in SSA form with the indexes that say which
// functions a call can reach.
type storeProgram struct {
	funcs []*ssa.Function
	// sites are the calls that return an error.
	sites []*errorSite
	// callers lists the sites that can reach a function.
	callers map[any][]*errorSite

	fieldValues  map[*types.Var][]ssa.Value
	globalValues map[*ssa.Global][]ssa.Value
	paramValues  map[*ssa.Parameter][]ssa.Value
	freeValues   map[*ssa.FreeVar][]ssa.Value
	byMethod     map[string][]types.Type
	implementers map[*types.Func][]*types.Func
	// module holds the packages the product declares.
	module map[*types.Package]bool

	params map[*ssa.Parameter]*errorFate
}

// errorSite is one call that returns an error.
type errorSite struct {
	instr ssa.CallInstruction
	// throughParam is the parameter of the enclosing function that is called,
	// or nil. Such a call fails as the function its caller hands over.
	throughParam *ssa.Parameter
	callees      []any
	origins      origins
	fate         *errorFate
}

func functionKey(fn *ssa.Function) any {
	if obj, ok := fn.Object().(*types.Func); ok {
		return obj.Origin()
	}
	return fn
}

func buildStoreProgram(typed *invariants.Program) *storeProgram {
	prog := ssa.NewProgram(typed.Fset, ssa.InstantiateGenerics)
	created := map[*types.Package]bool{}
	var create func(*types.Package)
	create = func(tp *types.Package) {
		if tp == nil || created[tp] {
			return
		}
		created[tp] = true
		for _, imp := range tp.Imports() {
			create(imp)
		}
		if pkg, ok := typed.Packages[tp.Path()]; ok {
			files, info := buildableSyntax(pkg)
			prog.CreatePackage(tp, files, info, true)
			return
		}
		prog.CreatePackage(tp, nil, nil, true)
	}
	p := &storeProgram{
		callers:     map[any][]*errorSite{},
		fieldValues: map[*types.Var][]ssa.Value{}, globalValues: map[*ssa.Global][]ssa.Value{},
		paramValues: map[*ssa.Parameter][]ssa.Value{}, freeValues: map[*ssa.FreeVar][]ssa.Value{},
		byMethod: map[string][]types.Type{}, implementers: map[*types.Func][]*types.Func{},
		params: map[*ssa.Parameter]*errorFate{}, module: map[*types.Package]bool{},
	}
	var sqlPkg *types.Package
	for _, path := range typed.Order {
		pkg := typed.Packages[path]
		create(pkg.Types)
		p.module[pkg.Types] = true
		for _, obj := range pkg.Info.Uses {
			create(obj.Pkg())
			if obj.Pkg() != nil && obj.Pkg().Path() == "database/sql" {
				sqlPkg = obj.Pkg()
			}
		}
		for _, sel := range pkg.Info.Selections {
			create(sel.Obj().Pkg())
		}
		p.indexMethods(pkg.Types)
	}
	if sqlPkg != nil {
		p.indexMethods(sqlPkg)
	}
	prog.Build()
	functions := ssautil.AllFunctions(prog)
	// AllFunctions leaves out methods of unexported types that no call names.
	for _, holders := range p.byMethod {
		for _, holder := range holders {
			methods := prog.MethodSets.MethodSet(holder)
			for i := range methods.Len() {
				if fn := prog.MethodValue(methods.At(i)); fn != nil {
					functions[fn] = true
					for _, inner := range fn.AnonFuncs {
						functions[inner] = true
					}
				}
			}
		}
	}
	for fn := range functions {
		if fn.Blocks != nil {
			p.funcs = append(p.funcs, fn)
		}
	}
	p.indexValues()
	p.indexSites()
	return p
}

func (p *storeProgram) indexMethods(pkg *types.Package) {
	for _, name := range pkg.Scope().Names() {
		obj, ok := pkg.Scope().Lookup(name).(*types.TypeName)
		if !ok || obj.IsAlias() || types.IsInterface(obj.Type()) {
			continue
		}
		named, ok := obj.Type().(*types.Named)
		if !ok || named.TypeParams().Len() > 0 {
			continue
		}
		ptr := types.NewPointer(named)
		methods := types.NewMethodSet(ptr)
		for i := range methods.Len() {
			method := methods.At(i).Obj().Name()
			p.byMethod[method] = append(p.byMethod[method], ptr)
		}
	}
}

// indexValues records what is stored in fields and variables, bound by
// closures and handed to parameters.
func (p *storeProgram) indexValues() {
	for _, fn := range p.funcs {
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				switch instr := instr.(type) {
				case *ssa.Store:
					switch addr := instr.Addr.(type) {
					case *ssa.FieldAddr:
						if field := fieldOf(addr.X.Type(), addr.Field); field != nil {
							p.fieldValues[field] = append(p.fieldValues[field], instr.Val)
						}
					case *ssa.Global:
						p.globalValues[addr] = append(p.globalValues[addr], instr.Val)
					}
				case *ssa.MakeClosure:
					closure := instr.Fn.(*ssa.Function)
					for i, bound := range instr.Bindings {
						p.freeValues[closure.FreeVars[i]] = append(p.freeValues[closure.FreeVars[i]], bound)
					}
				case ssa.CallInstruction:
					common := instr.Common()
					if callee := common.StaticCallee(); callee != nil {
						for i, arg := range common.Args {
							if i < len(callee.Params) {
								p.paramValues[callee.Params[i]] = append(p.paramValues[callee.Params[i]], arg)
							}
						}
					}
				}
			}
		}
	}
}

func fieldOf(t types.Type, index int) *types.Var {
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if st, ok := t.Underlying().(*types.Struct); ok && index < st.NumFields() {
		return st.Field(index).Origin()
	}
	return nil
}

func (p *storeProgram) indexSites() {
	for _, fn := range p.funcs {
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				call, ok := instr.(ssa.CallInstruction)
				if !ok || errorResult(call.Common().Signature()) < 0 {
					continue
				}
				site := &errorSite{instr: call}
				p.sites = append(p.sites, site)
				common := call.Common()
				if param, ok := common.Value.(*ssa.Parameter); ok && !common.IsInvoke() {
					site.throughParam = param
					continue
				}
				site.callees = p.callees(common)
				for _, callee := range site.callees {
					p.callers[callee] = append(p.callers[callee], site)
				}
			}
		}
	}
}

// callees lists the functions a call can reach, as function keys.
func (p *storeProgram) callees(common *ssa.CallCommon) []any {
	if common.IsInvoke() {
		var out []any
		for _, method := range p.implementations(common.Value.Type(), common.Method) {
			out = append(out, method)
		}
		return append(out, common.Method.Origin())
	}
	var out []any
	for _, fn := range p.functionsIn(common.Value) {
		out = append(out, functionKey(fn))
	}
	return out
}

func (p *storeProgram) implementations(t types.Type, method *types.Func) []*types.Func {
	if out, ok := p.implementers[method]; ok {
		return out
	}
	iface, _ := t.Underlying().(*types.Interface)
	var out []*types.Func
	// An interface of the standard library, such as io.Writer, says nothing
	// about which of its many implementations a call reaches.
	if iface != nil && p.module[method.Pkg()] {
		for _, candidate := range p.byMethod[method.Name()] {
			if !types.Implements(candidate, iface) {
				continue
			}
			obj, _, _ := types.LookupFieldOrMethod(candidate, true, method.Pkg(), method.Name())
			if fn, ok := obj.(*types.Func); ok && !slices.Contains(out, fn.Origin()) {
				out = append(out, fn.Origin())
			}
		}
	}
	p.implementers[method] = out
	return out
}

// functionsIn lists the functions a value can hold.
func (p *storeProgram) functionsIn(v ssa.Value) []*ssa.Function {
	var out []*ssa.Function
	seen := map[ssa.Value]bool{}
	var walk func(ssa.Value)
	walkAll := func(values []ssa.Value) {
		for _, value := range values {
			walk(value)
		}
	}
	walk = func(v ssa.Value) {
		if v == nil || seen[v] {
			return
		}
		seen[v] = true
		switch v := v.(type) {
		case *ssa.Function:
			out = append(out, v)
		case *ssa.MakeClosure:
			walk(v.Fn)
		case *ssa.Phi:
			walkAll(v.Edges)
		case *ssa.ChangeType:
			walk(v.X)
		case *ssa.Parameter:
			walkAll(p.paramValues[v])
		case *ssa.FreeVar:
			walkAll(p.freeValues[v])
		case *ssa.Field:
			walkAll(p.fieldValues[fieldOf(v.X.Type(), v.Field)])
		case *ssa.UnOp:
			switch addr := v.X.(type) {
			case *ssa.FieldAddr:
				walkAll(p.fieldValues[fieldOf(addr.X.Type(), addr.Field)])
			case *ssa.Global:
				walkAll(p.globalValues[addr])
			case *ssa.FreeVar:
				for _, cell := range p.freeValues[addr] {
					walkAll(storedIn(cell))
				}
			case *ssa.Alloc:
				walkAll(storedIn(addr))
			}
		}
	}
	walk(v)
	return out
}

func storedIn(cell ssa.Value) []ssa.Value {
	if cell.Referrers() == nil {
		return nil
	}
	var out []ssa.Value
	for _, ref := range *cell.Referrers() {
		if store, ok := ref.(*ssa.Store); ok && store.Addr == cell {
			out = append(out, store.Val)
		}
	}
	return out
}

// origins names the stores whose error a call can carry: the disk, and each
// package that asks the database for its facts.
type origins map[string]bool

const originDisk = "disk"

// databasePackage holds the generated queries; the package that calls one asks
// the question.
const databasePackage = "github.com/lycaon/lycaon/internal/db"

// add merges more and reports whether anything was new. A question put through
// the generated queries counts for asker, the package that put it.
func (o origins) add(more origins, asker string) bool {
	before := len(o)
	for origin := range more {
		if origin == databasePackage {
			origin = asker
		}
		o[origin] = true
	}
	return len(o) > before
}

func packagePath(fn *ssa.Function) string {
	for fn.Parent() != nil {
		fn = fn.Parent()
	}
	if fn.Pkg != nil {
		return fn.Pkg.Pkg.Path()
	}
	if obj := fn.Object(); obj != nil && obj.Pkg() != nil {
		return obj.Pkg().Path()
	}
	return ""
}

// markBearing finds every call whose error can be the error of a store: the
// store calls themselves, and the calls of functions that return such an error.
func (p *storeProgram) markBearing() {
	var queue []*errorSite
	mark := func(site *errorSite, from origins) {
		if site.origins == nil {
			site.origins = origins{}
		}
		if site.origins.add(from, packagePath(site.instr.Parent())) {
			queue = append(queue, site)
		}
	}
	bearing := map[any]origins{}
	// handed are the parameters whose function's error the function returns.
	handed := map[*ssa.Parameter]bool{}
	originsOf := func(arg ssa.Value) origins {
		out := origins{}
		for _, fn := range p.functionsIn(arg) {
			out.add(bearing[functionKey(fn)], databasePackage)
		}
		return out
	}
	for _, site := range p.sites {
		if site.throughParam != nil {
			if p.fateOf(site).returned {
				handed[site.throughParam] = true
			}
			continue
		}
		for _, callee := range site.callees {
			fn, ok := callee.(*types.Func)
			if !ok || !isStoreCall(fn) {
				continue
			}
			if fn.Pkg().Path() == "database/sql" {
				mark(site, origins{databasePackage: true})
			} else {
				mark(site, origins{originDisk: true})
			}
		}
	}
	for {
		for len(queue) > 0 {
			site := queue[0]
			queue = queue[1:]
			if !p.fateOf(site).returned {
				continue
			}
			key := functionKey(site.instr.Parent())
			if bearing[key] == nil {
				bearing[key] = origins{}
			}
			if !bearing[key].add(site.origins, databasePackage) {
				continue
			}
			for _, caller := range p.callers[key] {
				mark(caller, bearing[key])
			}
		}
		// A function that returns the error of a function it was handed fails
		// as that function does.
		for param := range handed {
			fn := param.Parent()
			index := slices.Index(fn.Params, param)
			for _, caller := range p.callers[functionKey(fn)] {
				common := caller.instr.Common()
				if common.IsInvoke() || index >= len(common.Args) {
					continue
				}
				mark(caller, originsOf(common.Args[index]))
			}
		}
		if len(queue) == 0 {
			break
		}
	}
	for _, site := range p.sites {
		if site.throughParam == nil {
			continue
		}
		for _, value := range p.paramValues[site.throughParam] {
			mark(site, originsOf(value))
		}
	}
}

// buildableSyntax is a package's syntax for the SSA builder. The checker
// leaves C untyped, so a function whose body reaches C is built without its
// body.
func buildableSyntax(pkg *invariants.TypedPackage) ([]*ast.File, *types.Info) {
	if !slices.ContainsFunc(pkg.Files, func(f *invariants.GoFile) bool { return f.Imports("C") }) {
		return pkg.Syntax(), pkg.Info
	}
	files := make([]*ast.File, 0, len(pkg.Files))
	for _, source := range pkg.Syntax() {
		file := *source
		file.Decls = slices.Clone(source.Decls)
		for i, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil && reachesC(fn.Body) {
				external := *fn
				external.Body = nil
				file.Decls[i] = &external
			}
		}
		files = append(files, &file)
	}
	info := *pkg.Info
	info.InitOrder = slices.DeleteFunc(slices.Clone(info.InitOrder), func(init *types.Initializer) bool { return reachesC(init.Rhs) })
	return files, &info
}

func reachesC(node ast.Node) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "C" {
				found = true
			}
		}
		return !found
	})
	return found
}
