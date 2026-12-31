package specsync

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

// handlerErrorTree names the HTTP handler layer of a module the
// declared-errors invariant scans.
type handlerErrorTree struct {
	// scope lists the import-path prefixes of the packages whose named types
	// are candidates for dispatch.
	scope []string
	// httpLayer is the import-path prefix the handler call graph stays within.
	httpLayer string
	// register lists the registration functions (types.Func.FullName) whose
	// arguments pair an operation variable with its handler.
	register map[string]bool
	// codeType and errorBody are the error code type and the error body
	// struct whose Code field every error response is built through.
	codeType  string
	errorBody string
}

// Keep the source position after releasing the SSA program.
type handlerIssue struct {
	pos     token.Pos
	key     string
	message string
}

// handlerErrors is what one registered handler can answer.
type handlerErrors struct {
	site      token.Pos
	operation string // the operation variable's name
	handler   string
	roots     []*ssa.Function
	codes     map[string]bool
	// unresolved are the code values the scan could not trace to constants.
	unresolved map[handlerIssue]bool
}

// handlerErrorProgram is the SSA program of one module with the indexes the
// code resolution consults.
type handlerErrorProgram struct {
	tree      handlerErrorTree
	moduleDir string
	prog      *ssa.Program
	funcs     map[*ssa.Function]bool
	// layerTypes are the named types declared in the HTTP layer, the
	// candidates for an interface call made inside it; programTypes are every
	// named type with bodies, the candidates when a code is returned.
	layerTypes   []*types.Named
	programTypes []*types.Named
	// fieldCodes, mapCodes, and globalCodes are the values stored anywhere
	// in the program into a code-typed struct field, map, or variable.
	fieldStores  map[string][]storedValue
	mapStores    map[string][]storedValue
	globalStores map[*ssa.Global][]storedValue
	// errorStores are the errors stored into each struct field.
	errorStores map[errorField][]storedValue
	flows       map[*ssa.Function]map[int]bool
	flowing     map[*ssa.Function]bool
	emitted     map[*ssa.Function]*codeSet
	// callSites are the static calls of each function, for values a function
	// stores or returns from its parameters.
	callSites map[*ssa.Function][]callSite
	// pairs memoizes each function's error bodies with details.
	pairs     map[*ssa.Function][]detailPair
	pairing   map[*ssa.Function]bool
	sentinels *sentinelAnalysis
}

func (p *handlerErrorProgram) analyzeFallbacks(typed *invariants.Program, status func(string) int) {
	p.sentinels = buildSentinelAnalysis(p, typed, status)
}

func (p *handlerErrorProgram) isFallbackEdge(caller, callee *ssa.Function) bool {
	if p.sentinels == nil {
		return false
	}
	for _, edge := range p.sentinels.fallbacks[caller] {
		if edge.emitter.fn == callee {
			return true
		}
	}
	return false
}

// callSite is one static call and the function making it.
type callSite struct {
	common *ssa.CallCommon
	fn     *ssa.Function
}

type storedValue struct {
	value ssa.Value
	fn    *ssa.Function
}

// codeSet is a resolution result: constant codes plus the sites whose code
// the scan could not trace.
type codeSet struct {
	codes      map[string]bool
	unresolved map[handlerIssue]bool
}

func newCodeSet() *codeSet {
	return &codeSet{codes: map[string]bool{}, unresolved: map[handlerIssue]bool{}}
}

func (c *codeSet) merge(other *codeSet) {
	for code := range other.codes {
		c.codes[code] = true
	}
	for site := range other.unresolved {
		c.unresolved[site] = true
	}
}

// load builds the SSA program from the type-checked packages reachable from
// tree.httpLayer (within tree.scope) that can reference tree.codeType or live
// in tree.httpLayer.
func (tree handlerErrorTree) load(typed *invariants.Program, moduleDir string) *handlerErrorProgram {
	reachable := map[string]bool{}
	var markImports func(*types.Package)
	markImports = func(tp *types.Package) {
		if tp == nil || reachable[tp.Path()] {
			return
		}
		reachable[tp.Path()] = true
		for _, imp := range tp.Imports() {
			markImports(imp)
		}
	}
	for _, path := range typed.Order {
		if strings.HasPrefix(path, tree.httpLayer) {
			if pkg := typed.Packages[path]; pkg != nil {
				markImports(pkg.Types)
			}
		}
	}

	codePkg := ""
	if dot := strings.LastIndex(tree.codeType, "."); dot > 0 {
		codePkg = tree.codeType[:dot]
	}
	hasCodePkg := map[string]bool{}
	var importsCode func(*types.Package) bool
	importsCode = func(tp *types.Package) bool {
		if tp == nil {
			return false
		}
		if v, ok := hasCodePkg[tp.Path()]; ok {
			return v
		}
		hasCodePkg[tp.Path()] = false
		if tp.Path() == codePkg {
			hasCodePkg[tp.Path()] = true
			return true
		}
		for _, imp := range tp.Imports() {
			if importsCode(imp) {
				hasCodePkg[tp.Path()] = true
				return true
			}
		}
		return false
	}
	// Packages outside httpLayer whose functions are transitively called from
	// httpLayer and return map[string]any can supply ErrorResponse.Details keys.
	detailsHelperPkgs := map[string]bool{}
	var detailsQueue []string
	for _, path := range typed.Order {
		if strings.HasPrefix(path, tree.httpLayer) {
			detailsQueue = append(detailsQueue, path)
		}
	}
	for len(detailsQueue) > 0 {
		path := detailsQueue[0]
		detailsQueue = detailsQueue[1:]
		pkg := typed.Packages[path]
		if pkg == nil || pkg.Info == nil {
			continue
		}
		visitCallee := func(fn *types.Func) {
			if fn == nil || fn.Pkg() == nil {
				return
			}
			target := fn.Pkg().Path()
			if !tree.inScope(target) || strings.HasPrefix(target, tree.httpLayer) || detailsHelperPkgs[target] {
				return
			}
			if returnsStringAnyMap(fn.Type()) {
				detailsHelperPkgs[target] = true
				detailsQueue = append(detailsQueue, target)
			}
		}
		for _, obj := range pkg.Info.Uses {
			if fn, ok := obj.(*types.Func); ok {
				visitCallee(fn)
			}
		}
		for _, sel := range pkg.Info.Selections {
			if fn, ok := sel.Obj().(*types.Func); ok {
				visitCallee(fn)
			}
		}
	}

	hasErrorType := func(pkg *invariants.TypedPackage) bool {
		if pkg == nil || pkg.Types == nil || !tree.inScope(pkg.Path) || !reachable[pkg.Path] {
			return false
		}
		if strings.HasPrefix(pkg.Path, tree.httpLayer) || detailsHelperPkgs[pkg.Path] {
			return true
		}
		if tree.codeType == "" && tree.errorBody == "" {
			return true
		}
		if codePkg != "" && !importsCode(pkg.Types) {
			return false
		}
		return packageMentionsType(pkg, tree.codeType, tree.errorBody)
	}

	prog := ssa.NewProgram(typed.Fset, ssa.InstantiateGenerics)
	created := map[*types.Package]bool{}
	var create func(*types.Package)
	create = func(tp *types.Package) {
		if created[tp] {
			return
		}
		created[tp] = true
		for _, imp := range tp.Imports() {
			create(imp)
		}
		if pkg, ok := typed.Packages[tp.Path()]; ok && hasErrorType(pkg) {
			files, info := ssaSyntax(pkg)
			prog.CreatePackage(tp, files, info, true)
			return
		}
		prog.CreatePackage(tp, nil, nil, true)
	}
	var ssaPkgs []*ssa.Package
	for _, path := range typed.Order {
		pkg := typed.Packages[path]
		if !hasErrorType(pkg) {
			continue
		}
		create(pkg.Types)
		ssaPkgs = append(ssaPkgs, prog.Package(pkg.Types))
		// Export data reaches packages no import lists, such as the package
		// of a method called on a value another package returns.
		for _, obj := range pkg.Info.Uses {
			if obj.Pkg() != nil {
				create(obj.Pkg())
			}
		}
		for _, sel := range pkg.Info.Selections {
			if sel.Obj().Pkg() != nil {
				create(sel.Obj().Pkg())
			}
		}
	}
	prog.Build()
	p := &handlerErrorProgram{
		tree: tree, moduleDir: moduleDir, prog: prog, funcs: ssautil.AllFunctions(prog),
		fieldStores: map[string][]storedValue{}, mapStores: map[string][]storedValue{},
		globalStores: map[*ssa.Global][]storedValue{},
		errorStores:  map[errorField][]storedValue{},
		flows:        map[*ssa.Function]map[int]bool{}, flowing: map[*ssa.Function]bool{},
		emitted: map[*ssa.Function]*codeSet{}, callSites: map[*ssa.Function][]callSite{},
		pairs: map[*ssa.Function][]detailPair{}, pairing: map[*ssa.Function]bool{},
	}
	for _, pkg := range ssaPkgs {
		if pkg == nil {
			continue
		}
		for _, member := range pkg.Members {
			typ, ok := member.(*ssa.Type)
			if !ok {
				continue
			}
			if named, ok := typ.Type().(*types.Named); ok && named.TypeParams().Len() == 0 {
				p.programTypes = append(p.programTypes, named)
				if p.inLayer(pkg.Pkg) {
					p.layerTypes = append(p.layerTypes, named)
				}
			}
		}
	}
	p.indexStores()
	return p
}

// ssaSyntax is a package's syntax and type information for the SSA builder.
// The checker leaves C untyped, so a function whose body reaches C is built
// as an external function and a package variable whose initializer reaches C
// starts zero. The corpus syntax itself is not changed.
func ssaSyntax(pkg *invariants.TypedPackage) ([]*ast.File, *types.Info) {
	if !slices.ContainsFunc(pkg.Files, func(f *invariants.GoFile) bool { return f.Imports("C") }) {
		return pkg.Syntax(), pkg.Info
	}
	files := make([]*ast.File, 0, len(pkg.Files))
	for _, astFile := range pkg.Syntax() {
		file := *astFile
		file.Decls = slices.Clone(astFile.Decls)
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

func (tree handlerErrorTree) inScope(path string) bool {
	for _, prefix := range tree.scope {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// packageMentionsType reports whether any typed expression, definition, or use
// in pkg references a named type matching codeType or errorBody.
func packageMentionsType(pkg *invariants.TypedPackage, codeType, errorBody string) bool {
	seen := map[types.Type]bool{}
	var matches func(types.Type) bool
	matches = func(t types.Type) bool {
		if t == nil || seen[t] {
			return false
		}
		seen[t] = true
		switch tt := t.(type) {
		case *types.Named:
			if obj := tt.Obj(); obj != nil && obj.Pkg() != nil {
				full := obj.Pkg().Path() + "." + obj.Name()
				if full == codeType || full == errorBody {
					return true
				}
			}
			return matches(tt.Underlying())
		case *types.Alias:
			return matches(types.Unalias(tt))
		case *types.Pointer:
			return matches(tt.Elem())
		case *types.Slice:
			return matches(tt.Elem())
		case *types.Array:
			return matches(tt.Elem())
		case *types.Chan:
			return matches(tt.Elem())
		case *types.Map:
			return matches(tt.Key()) || matches(tt.Elem())
		case *types.Tuple:
			for i := 0; i < tt.Len(); i++ {
				if matches(tt.At(i).Type()) {
					return true
				}
			}
		case *types.Signature:
			return matches(tt.Params()) || matches(tt.Results())
		case *types.Struct:
			for i := 0; i < tt.NumFields(); i++ {
				if matches(tt.Field(i).Type()) {
					return true
				}
			}
		}
		return false
	}
	for _, tv := range pkg.Info.Types {
		if matches(tv.Type) {
			return true
		}
	}
	for _, obj := range pkg.Info.Defs {
		if obj != nil && matches(obj.Type()) {
			return true
		}
	}
	return false
}

// returnsStringAnyMap reports whether sig returns a map with string keys
// (such as map[string]any used for ErrorResponse.Details).
func returnsStringAnyMap(t types.Type) bool {
	sig, ok := t.(*types.Signature)
	if !ok {
		return false
	}
	res := sig.Results()
	for i := 0; i < res.Len(); i++ {
		m, ok := res.At(i).Type().Underlying().(*types.Map)
		if !ok {
			continue
		}
		if b, ok := m.Key().Underlying().(*types.Basic); ok && b.Kind() == types.String {
			return true
		}
	}
	return false
}

func (p *handlerErrorProgram) inLayer(pkg *types.Package) bool {
	return pkg != nil && strings.HasPrefix(pkg.Path(), p.tree.httpLayer)
}

func (p *handlerErrorProgram) isCodeType(t types.Type) bool {
	return types.TypeString(t, nil) == p.tree.codeType
}

// indexStores records every value the program stores into a code-typed field,
// map, or package variable, so a code read back from one resolves to them. It
// also records what function a package variable holds.
func (p *handlerErrorProgram) indexStores() {
	for fn := range p.funcs {
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				switch in := instr.(type) {
				case ssa.CallInstruction:
					if callee := in.Common().StaticCallee(); callee != nil {
						p.callSites[callee] = append(p.callSites[callee], callSite{in.Common(), fn})
					}
				case *ssa.Store:
					if _, ok := in.Val.Type().Underlying().(*types.Signature); ok {
						if global, ok := in.Addr.(*ssa.Global); ok {
							p.globalStores[global] = append(p.globalStores[global], storedValue{in.Val, fn})
						}
						continue
					}
					if field, ok := errorFieldOf(in.Addr); ok {
						p.errorStores[field] = append(p.errorStores[field], storedValue{in.Val, fn})
						continue
					}
					if !p.isCodeType(in.Val.Type()) {
						continue
					}
					switch addr := in.Addr.(type) {
					case *ssa.FieldAddr:
						key := fieldKey(addr.X.Type().Underlying().(*types.Pointer).Elem(), addr.Field)
						p.fieldStores[key] = append(p.fieldStores[key], storedValue{in.Val, fn})
					case *ssa.Global:
						p.globalStores[addr] = append(p.globalStores[addr], storedValue{in.Val, fn})
					}
				case *ssa.MapUpdate:
					if p.isCodeType(in.Value.Type()) {
						key := types.TypeString(in.Map.Type(), nil)
						p.mapStores[key] = append(p.mapStores[key], storedValue{in.Value, fn})
					}
				}
			}
		}
	}
}

// errorField is a field of type error in one struct type. The type itself is
// the key, so two local types of the same name stay apart.
type errorField struct {
	owner types.Type
	index int
}

func errorFieldOf(addr ssa.Value) (errorField, bool) {
	field, ok := addr.(*ssa.FieldAddr)
	if !ok || !types.Identical(field.Type().Underlying().(*types.Pointer).Elem(), errorNamedType) {
		return errorField{}, false
	}
	return errorField{types.Unalias(field.X.Type().Underlying().(*types.Pointer).Elem()), field.Field}, true
}

func fieldKey(structType types.Type, field int) string {
	return fmt.Sprintf("%s#%d", types.TypeString(structType, nil), field)
}

// scan maps every registered handler to the codes it can answer.
func (p *handlerErrorProgram) scan() ([]*handlerErrors, []handlerIssue) {
	var out []*handlerErrors
	var problems []handlerIssue
	for fn := range p.funcs {
		if !p.inLayer(fnPackage(fn)) {
			continue
		}
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				call, ok := instr.(*ssa.Call)
				if !ok {
					continue
				}
				callee := call.Call.StaticCallee()
				if callee == nil || callee.Object() == nil || !p.tree.register[callee.Object().(*types.Func).FullName()] {
					continue
				}
				entry, err := p.registration(call)
				if err != nil {
					problems = append(problems, handlerIssue{call.Pos(), "registration:" + fn.Name(), err.Error()})
					continue
				}
				out = append(out, entry)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].operation < out[j].operation })
	return out, problems
}

// registration reads one registration call: the operation is the argument
// loaded from a package variable, the handler the last argument.
func (p *handlerErrorProgram) registration(call *ssa.Call) (*handlerErrors, error) {
	args := call.Call.Args
	var operation string
	for _, arg := range args {
		if load, ok := arg.(*ssa.UnOp); ok && load.Op == token.MUL {
			if global, ok := load.X.(*ssa.Global); ok {
				operation = global.Name()
			}
		}
	}
	if operation == "" {
		return nil, fmt.Errorf("no operation variable among the arguments")
	}
	roots := handlerRoots(args[len(args)-1])
	if len(roots) == 0 {
		return nil, fmt.Errorf("%s: the handler argument is not a function value", operation)
	}
	root := roots[0]
	codes := newCodeSet()
	reached, fallbackUnresolved := p.reachWithFallbacks(roots...)
	for _, site := range fallbackUnresolved {
		codes.unresolved[site] = true
	}
	for fn := range reached {
		if _, ok := p.emitted[fn]; !ok {
			p.emitted[fn] = p.emittedIn(fn)
		}
		codes.merge(p.emitted[fn])
	}
	module := strings.TrimSuffix(p.tree.httpLayer, "/internal/api") + "/"
	handler := strings.ReplaceAll(strings.TrimSuffix(root.String(), "$bound"), module, "")
	return &handlerErrors{site: call.Pos(), operation: operation, handler: handler, roots: roots, codes: codes.codes, unresolved: codes.unresolved}, nil
}

// handlerRoots are the functions a handler argument runs: the function value
// itself, or for a wrapper call (panic recovery, request fencing) the handler
// it wraps and the closure it returns.
func handlerRoots(v ssa.Value) []*ssa.Function {
	if fn := functionValue(v); fn != nil {
		return []*ssa.Function{fn}
	}
	call, ok := v.(*ssa.Call)
	if !ok {
		return nil
	}
	var roots []*ssa.Function
	for _, arg := range call.Call.Args {
		if fn := functionValue(arg); fn != nil {
			roots = append(roots, fn)
		}
	}
	if callee := call.Call.StaticCallee(); callee != nil {
		for _, block := range callee.Blocks {
			if ret, ok := block.Instrs[len(block.Instrs)-1].(*ssa.Return); ok && len(ret.Results) == 1 {
				if fn := functionValue(ret.Results[0]); fn != nil {
					roots = append(roots, fn)
				}
			}
		}
	}
	return roots
}

// functionValue unwraps a function value: a function, a closure, or a bound
// method, through conversions to a named function type.
func functionValue(v ssa.Value) *ssa.Function {
	for {
		switch value := v.(type) {
		case *ssa.Function:
			return value
		case *ssa.MakeClosure:
			return value.Fn.(*ssa.Function)
		case *ssa.ChangeType:
			v = value.X
		case *ssa.MakeInterface:
			v = value.X
		default:
			return nil
		}
	}
}

func fnPackage(fn *ssa.Function) *types.Package {
	if fn.Pkg != nil {
		return fn.Pkg.Pkg
	}
	if obj := fn.Object(); obj != nil {
		return obj.Pkg()
	}
	return nil
}

// reach is the handler's static call graph within the HTTP layer: static
// callees, function values it creates or passes, and every HTTP-layer method
// an interface call there may dispatch to. Synthetic wrappers are followed.
func (p *handlerErrorProgram) reach(roots ...*ssa.Function) map[*ssa.Function]bool {
	reached, _ := p.reachWithFallbacks(roots...)
	return reached
}

func (p *handlerErrorProgram) reachWithoutFallbacks(roots ...*ssa.Function) map[*ssa.Function]bool {
	seen := map[*ssa.Function]bool{}
	queue := append([]*ssa.Function(nil), roots...)
	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		if seen[fn] {
			continue
		}
		seen[fn] = true
		for _, callee := range p.callees(fn) {
			if p.isFallbackEdge(fn, callee) {
				continue
			}
			if !seen[callee] && (callee.Synthetic != "" || p.inLayer(fnPackage(callee))) {
				queue = append(queue, callee)
			}
		}
	}
	return seen
}

func (p *handlerErrorProgram) reachWithFallbacks(roots ...*ssa.Function) (map[*ssa.Function]bool, []handlerIssue) {
	seen := p.reachWithoutFallbacks(roots...)
	if p.sentinels == nil || len(p.sentinels.fallbacks) == 0 {
		return seen, nil
	}
	var unresolved []handlerIssue
	for caller, edges := range p.sentinels.fallbacks {
		if !seen[caller] {
			continue
		}
		for _, edge := range edges {
			if seen[edge.emitter.fn] {
				continue
			}
			attainable, unres := p.fallbackEdgeAttainable(edge, seen)
			unresolved = append(unresolved, unres...)
			if attainable {
				for fn := range p.reachWithoutFallbacks(edge.emitter.fn) {
					seen[fn] = true
				}
			}
		}
	}
	return seen, unresolved
}

func (p *handlerErrorProgram) callees(fn *ssa.Function) []*ssa.Function {
	var out []*ssa.Function
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			if call, ok := instr.(ssa.CallInstruction); ok {
				out = append(out, p.targets(call.Common())...)
			}
			for _, operand := range instr.Operands(nil) {
				if operand == nil {
					continue
				}
				if value := functionValue(*operand); value != nil {
					out = append(out, value)
				}
			}
		}
	}
	return out
}

// targets resolves a call: its static callee, or for an interface call each
// HTTP-layer type's method of that name that implements the interface.
func (p *handlerErrorProgram) targets(common *ssa.CallCommon) []*ssa.Function {
	if callee := common.StaticCallee(); callee != nil {
		return []*ssa.Function{callee}
	}
	if !common.IsInvoke() {
		if fn := functionValue(common.Value); fn != nil {
			return []*ssa.Function{fn}
		}
		return nil
	}
	iface, ok := common.Value.Type().Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	var out []*ssa.Function
	for _, named := range p.layerTypes {
		for _, recv := range []types.Type{named, types.NewPointer(named)} {
			if !types.Implements(recv, iface) {
				continue
			}
			if sel := p.prog.MethodSets.MethodSet(recv).Lookup(common.Method.Pkg(), common.Method.Name()); sel != nil {
				if fn := p.prog.MethodValue(sel); fn != nil {
					out = append(out, fn)
				}
			}
			break
		}
	}
	return out
}

func (p *handlerErrorProgram) position(pos token.Pos) string {
	position := p.prog.Fset.Position(pos)
	file := position.Filename
	if rel, err := filepath.Rel(p.moduleDir, file); err == nil {
		file = filepath.ToSlash(rel)
	}
	return fmt.Sprintf("%s:%d", file, position.Line)
}
