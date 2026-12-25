package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const modulePath = "github.com/lycaon/lycaon/"

// valueCopy is one place where a value reaches a variable, field, parameter or
// result of this module.
type valueCopy struct {
	info *types.Info
	file *invariants.GoFile
	to   types.Object
	from ast.Expr
	// index selects a result of a call with several.
	index int
	// element marks a value put into or taken out of a list, map, channel or
	// pointer.
	element bool
	// call is set for an argument or a receiver, whose target is a parameter.
	call *ast.CallExpr
	// fromKeys and toKeys select the keys of a map instead of its entries.
	fromKeys, toKeys bool
}

// valueReader visits the copies in one file.
type valueReader struct {
	info  *types.Info
	file  *invariants.GoFile
	visit func(valueCopy)
}

func eachValueCopy(pkg *invariants.TypedPackage, visit func(valueCopy)) {
	for _, file := range pkg.Files {
		(&valueReader{info: pkg.Info, file: file, visit: visit}).read()
	}
}

func (v *valueReader) copy(c valueCopy) {
	if c.to == nil || c.to.Name() == "_" || !inModule(c.to) {
		return
	}
	c.info, c.file = v.info, v.file
	v.visit(c)
}

// assign pairs targets with values, or with the results of one call.
func (v *valueReader) assign(to []types.Object, from []ast.Expr) {
	for i, obj := range to {
		if len(from) == len(to) {
			v.copy(valueCopy{to: obj, from: from[i]})
		} else if len(from) == 1 {
			v.copy(valueCopy{to: obj, from: from[0], index: i})
		}
	}
}

func (v *valueReader) read() {
	var results []*types.Tuple
	var stack []ast.Node
	ast.Inspect(v.file.Syntax(), func(n ast.Node) bool {
		if n == nil {
			switch stack[len(stack)-1].(type) {
			case *ast.FuncDecl, *ast.FuncLit:
				results = results[:len(results)-1]
			}
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		switch node := n.(type) {
		case *ast.FuncDecl:
			results = append(results, resultsOf(v.info.TypeOf(node.Name)))
		case *ast.FuncLit:
			results = append(results, resultsOf(v.info.TypeOf(node)))
		case *ast.ReturnStmt:
			v.assign(tupleObjects(results[len(results)-1]), node.Results)
		case *ast.AssignStmt:
			v.readAssignment(node)
		case *ast.ValueSpec:
			to := make([]types.Object, len(node.Names))
			for i, name := range node.Names {
				to[i] = v.info.Defs[name]
			}
			v.assign(to, node.Values)
		case *ast.TypeSwitchStmt:
			v.readTypeSwitch(node)
		case *ast.RangeStmt:
			if node.Key != nil {
				to, _ := target(v.info, node.Key)
				v.copy(valueCopy{to: to, from: node.X, element: true, fromKeys: isMap(v.info.TypeOf(node.X))})
			}
			if node.Value != nil {
				to, _ := target(v.info, node.Value)
				v.copy(valueCopy{to: to, from: node.X, element: true})
			}
		case *ast.SendStmt:
			to, _ := target(v.info, node.Chan)
			v.copy(valueCopy{to: to, from: node.Value, element: true})
		case *ast.CompositeLit:
			v.readLiteral(node)
		case *ast.CallExpr:
			v.readArguments(node)
		}
		return true
	})
}

func (v *valueReader) readAssignment(node *ast.AssignStmt) {
	if node.Tok != token.ASSIGN && node.Tok != token.DEFINE {
		return
	}
	for i, lhs := range node.Lhs {
		to, element := target(v.info, lhs)
		if len(node.Lhs) == len(node.Rhs) {
			v.copy(valueCopy{to: to, from: node.Rhs[i], element: element})
		} else {
			v.copy(valueCopy{to: to, from: node.Rhs[0], index: i, element: element})
		}
		if index, ok := ast.Unparen(lhs).(*ast.IndexExpr); ok && isMap(v.info.TypeOf(index.X)) {
			v.copy(valueCopy{to: to, from: index.Index, element: true, toKeys: true})
		}
	}
}

// readTypeSwitch pairs the variable that each case declares with the value that
// the switch asks for its type.
func (v *valueReader) readTypeSwitch(node *ast.TypeSwitchStmt) {
	bound, ok := node.Assign.(*ast.AssignStmt)
	if !ok {
		return
	}
	for _, clause := range node.Body.List {
		v.copy(valueCopy{to: v.info.Implicits[clause], from: bound.Rhs[0]})
	}
}

func (v *valueReader) readLiteral(lit *ast.CompositeLit) {
	row, ok := pointee(v.info.TypeOf(lit)).Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i, elt := range lit.Elts {
		if kv, keyed := elt.(*ast.KeyValueExpr); keyed {
			if key, ok := kv.Key.(*ast.Ident); ok {
				v.copy(valueCopy{to: origin(v.info.Uses[key]), from: kv.Value})
			}
		} else if i < row.NumFields() {
			v.copy(valueCopy{to: origin(row.Field(i)), from: elt})
		}
	}
}

func (v *valueReader) readArguments(call *ast.CallExpr) {
	v.readStores(call)
	sig := calledSignature(v.info, call)
	if sig == nil {
		return
	}
	for i, param := range parametersOf(sig) {
		args, index, element := argumentsFor(v.info, sig, call, i)
		for _, arg := range args {
			v.copy(valueCopy{to: param, from: arg, index: index, element: element, call: call})
		}
	}
}

// readStores pairs the target of copy or maps.Copy with its source, and a value
// of a library type, such as a sync.Map, with the arguments of its methods.
func (v *valueReader) readStores(call *ast.CallExpr) {
	switch calleeName(v.info, call) {
	case "copy", "maps.Copy", "maps.Insert":
		to, _ := target(v.info, call.Args[0])
		v.copy(valueCopy{to: to, from: call.Args[1]})
		return
	}
	if fn := calledFunc(v.info, call); fn == nil || inModule(fn) {
		return
	}
	if receiver := receiverOf(v.info, call); receiver != nil {
		to, _ := target(v.info, receiver)
		for _, arg := range call.Args {
			v.copy(valueCopy{to: to, from: arg, element: true})
		}
	}
}

// receiverOf returns the value whose method call calls.
func receiverOf(info *types.Info, call *ast.CallExpr) ast.Expr {
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
		if method := info.Selections[sel]; method != nil && method.Kind() == types.MethodVal {
			return sel.X
		}
	}
	return nil
}

func inModule(obj types.Object) bool {
	return obj.Pkg() != nil && strings.HasPrefix(obj.Pkg().Path(), modulePath)
}

// parametersOf returns the parameters of sig, then the receiver of a method.
func parametersOf(sig *types.Signature) []types.Object {
	params := tupleObjects(sig.Params())
	if sig.Recv() != nil {
		params = append(params, origin(sig.Recv()))
	}
	return params
}

// argumentsFor returns the arguments that call gives parameter i. index selects
// a result where one call supplies every argument, and element marks variadic
// arguments.
func argumentsFor(info *types.Info, sig *types.Signature, call *ast.CallExpr, i int) (args []ast.Expr, index int, element bool) {
	count := sig.Params().Len()
	if i == count {
		if from := receiverOf(info, call); from != nil {
			args = []ast.Expr{from}
		}
		return args, 0, false
	}
	element = sig.Variadic() && !call.Ellipsis.IsValid() && i == count-1
	switch {
	case len(call.Args) == 1 && count > 1:
		return call.Args, i, element
	case element:
		return call.Args[min(i, len(call.Args)):], 0, true
	case i < len(call.Args):
		return call.Args[i : i+1], 0, false
	}
	return nil, 0, false
}

func isMap(typ types.Type) bool {
	if typ == nil {
		return false
	}
	_, ok := typ.Underlying().(*types.Map)
	return ok
}

// calledSignature returns the signature that declares the parameters and
// results of a call, also for a function value. A conversion or a builtin has
// none.
func calledSignature(info *types.Info, call *ast.CallExpr) *types.Signature {
	if fn := calledFunc(info, call); fn != nil {
		return fn.Signature()
	}
	if fun := info.Types[call.Fun]; fun.IsType() || fun.IsBuiltin() {
		return nil
	}
	return signatureOf(info.TypeOf(call.Fun))
}

func signatureOf(t types.Type) *types.Signature {
	if t == nil {
		return nil
	}
	sig, _ := t.Underlying().(*types.Signature)
	return sig
}

func resultsOf(t types.Type) *types.Tuple {
	if sig := signatureOf(t); sig != nil {
		return sig.Results()
	}
	return nil
}

func tupleObjects(t *types.Tuple) []types.Object {
	out := make([]types.Object, t.Len())
	for i := range out {
		out[i] = origin(t.At(i))
	}
	return out
}

// target returns what an assignment to expr sets, and whether it sets only an
// element or what a pointer refers to.
func target(info *types.Info, expr ast.Expr) (types.Object, bool) {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return info.ObjectOf(e), false
	case *ast.SelectorExpr:
		return origin(info.ObjectOf(e.Sel)), false
	case *ast.IndexExpr:
		obj, _ := target(info, e.X)
		return obj, true
	case *ast.StarExpr:
		obj, _ := target(info, e.X)
		return obj, true
	}
	return nil, false
}

func origin(obj types.Object) types.Object {
	if v, ok := obj.(*types.Var); ok {
		return v.Origin()
	}
	return obj
}

func calledFunc(info *types.Info, call *ast.CallExpr) *types.Func {
	var id *ast.Ident
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = fun
	case *ast.SelectorExpr:
		id = fun.Sel
	default:
		return nil
	}
	fn, ok := info.Uses[id].(*types.Func)
	if !ok {
		return nil
	}
	return fn.Origin()
}
