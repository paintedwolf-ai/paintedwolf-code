package forbiddencalls

import (
	"go/ast"
	"go/types"
	"slices"
)

// callTargets knows which functions a call through a function value or an
// interface can run. A signature stands for its function: the type checker
// gives every declaration its own parameters and results.
type callTargets struct {
	bodiesOf   map[types.Object][]*types.Signature
	throughsOf map[types.Object][]types.Object
	named      []*types.Named
	required   map[string][]*types.Func
	resolved   map[*types.Func][]*types.Func
	params     map[types.Object]*types.Func
}

func newCallTargets() *callTargets {
	return &callTargets{
		bodiesOf:   map[types.Object][]*types.Signature{},
		throughsOf: map[types.Object][]types.Object{},
		required:   map[string][]*types.Func{},
		resolved:   map[*types.Func][]*types.Func{},
		params:     map[types.Object]*types.Func{},
	}
}

// signatureKey identifies a declaration by its first result or parameter.
func signatureKey(sig *types.Signature) types.Object {
	if sig.Results().Len() > 0 {
		return origin(sig.Results().At(0))
	}
	if sig.Params().Len() > 0 {
		return origin(sig.Params().At(0))
	}
	return nil
}

// connect records that calls through one signature run body.
func (t *callTargets) connect(through, body *types.Signature) {
	if through == nil || body == nil {
		return
	}
	key := signatureKey(through)
	if key == nil || key == signatureKey(body) || through.Params().Len() != body.Params().Len() || through.Results().Len() != body.Results().Len() {
		return
	}
	t.bodiesOf[key] = append(t.bodiesOf[key], body)
	for i, param := range tupleObjects(body.Params()) {
		t.throughsOf[param] = append(t.throughsOf[param], origin(through.Params().At(i)))
	}
}

// readTypes collects the declared types, their methods and the methods that
// interfaces require.
func (t *callTargets) readTypes(info *types.Info, file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.TypeSpec:
			if obj, ok := info.Defs[node.Name].(*types.TypeName); ok && !obj.IsAlias() {
				if named, ok := obj.Type().(*types.Named); ok && !types.IsInterface(named) {
					t.named = append(t.named, named)
				}
			}
		case *ast.FuncDecl:
			if fn, ok := info.Defs[node.Name].(*types.Func); ok && node.Recv != nil {
				for _, param := range parametersOf(fn.Signature()) {
					t.params[param] = fn
				}
			}
		case *ast.InterfaceType:
			for _, field := range node.Methods.List {
				for _, name := range field.Names {
					if fn, ok := info.Defs[name].(*types.Func); ok {
						t.required[name.Name] = append(t.required[name.Name], fn)
						for _, value := range tupleObjects(fn.Signature().Results()) {
							t.params[value] = fn
						}
						for _, param := range parametersOf(fn.Signature()) {
							t.params[param] = fn
						}
					}
				}
			}
		}
		return true
	})
}

// implementations returns the methods that a call of an interface method can
// run, also those that a type takes from an embedded one.
func (t *callTargets) implementations(method *types.Func) []*types.Func {
	if known, ok := t.resolved[method]; ok {
		return known
	}
	var found []*types.Func
	if contract, ok := method.Signature().Recv().Type().Underlying().(*types.Interface); ok {
		seen := map[*types.Func]bool{}
		for _, named := range t.named {
			pointer := types.NewPointer(named)
			obj, _, _ := types.LookupFieldOrMethod(pointer, true, method.Pkg(), method.Name())
			fn, ok := obj.(*types.Func)
			if !ok || seen[fn.Origin()] || named.TypeParams().Len() == 0 && !types.Implements(pointer, contract) {
				continue
			}
			seen[fn.Origin()] = true
			found = append(found, fn.Origin())
		}
	}
	t.resolved[method] = found
	return found
}

func (t *callTargets) bodies(sig *types.Signature) []*types.Signature {
	key := signatureKey(sig)
	bodies := slices.Clone(t.bodiesOf[key])
	if method := t.params[key]; method != nil && types.IsInterface(method.Signature().Recv().Type()) {
		for _, fn := range t.implementations(method) {
			bodies = append(bodies, fn.Signature())
		}
	}
	return bodies
}

// throughs returns the parameters that hand their value to param when its
// function is called through a function value or an interface.
func (t *callTargets) throughs(param types.Object) []types.Object {
	out := slices.Clone(t.throughsOf[param])
	fn := t.params[param]
	if fn == nil || types.IsInterface(fn.Signature().Recv().Type()) {
		return out
	}
	for _, method := range t.required[fn.Name()] {
		for _, body := range t.implementations(method) {
			if body == fn {
				if through, ok := counterpart(body.Signature(), method.Signature(), param); ok {
					out = append(out, through)
				}
			}
		}
	}
	return out
}

// counterpart returns the parameter or result of to at the position that obj
// has in from.
func counterpart(from, to *types.Signature, obj types.Object) (types.Object, bool) {
	params := parametersOf(to)
	for i, candidate := range parametersOf(from) {
		if candidate == obj {
			if i < len(params) {
				return params[i], true
			}
			return nil, false
		}
	}
	for i, candidate := range tupleObjects(from.Results()) {
		if candidate == obj && i < to.Results().Len() {
			return origin(to.Results().At(i)), true
		}
	}
	return nil, false
}

// elementSignature returns the signature of a function, or of the functions in
// a list or a map.
func elementSignature(typ types.Type) *types.Signature {
	seen := map[*types.Named]bool{}
	for typ != nil {
		if named, ok := types.Unalias(typ).(*types.Named); ok {
			if seen[named] {
				return nil // a type that contains itself
			}
			seen[named] = true
		}
		switch t := typ.Underlying().(type) {
		case *types.Signature:
			return t
		case *types.Slice:
			typ = t.Elem()
		case *types.Array:
			typ = t.Elem()
		case *types.Map:
			typ = t.Elem()
		case *types.Pointer:
			typ = t.Elem()
		default:
			return nil
		}
	}
	return nil
}
