package gosafety

import (
	"go/ast"
	"go/types"
	"reflect"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// embeddedJSONMarshalerNeverHidesStructFields checks that no struct with
// exported JSON fields of its own inherits MarshalJSON or UnmarshalJSON solely
// from an embedded type when written or read via encoding/json.
func embeddedJSONMarshalerNeverHidesStructFields(r *invariants.Run) {
	checked := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for _, file := range pkg.Syntax() {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				methodName, argExpr, addressable, ok := jsonCallTarget(pkg, call)
				if !ok {
					return true
				}
				checked++
				argType := pkg.Info.TypeOf(argExpr)
				if argType == nil {
					return true
				}
				visited := map[types.Type]bool{}
				inspectJSONType(r, call, argType, addressable, methodName, visited)
				return true
			})
		}
	}
	r.Expect(checked, "encoding/json calls inspected")
}

func jsonCallTarget(pkg *invariants.TypedPackage, call *ast.CallExpr) (methodName string, arg ast.Expr, addressable bool, ok bool) {
	sel, isSel := unparen(call.Fun).(*ast.SelectorExpr)
	if !isSel {
		return "", nil, false, false
	}
	fn, isFunc := pkg.Info.Uses[sel.Sel].(*types.Func)
	if !isFunc || fn.Pkg() == nil || fn.Pkg().Path() != "encoding/json" {
		return "", nil, false, false
	}
	sig, isSig := fn.Type().(*types.Signature)
	if !isSig {
		return "", nil, false, false
	}
	if sig.Recv() == nil {
		switch fn.Name() {
		case "Marshal", "MarshalIndent":
			if len(call.Args) >= 1 {
				return "MarshalJSON", call.Args[0], false, true
			}
		case "Unmarshal":
			if len(call.Args) >= 2 {
				return "UnmarshalJSON", call.Args[1], true, true
			}
		}
		return "", nil, false, false
	}
	recvType := sig.Recv().Type()
	if ptr, isPtr := recvType.(*types.Pointer); isPtr {
		recvType = ptr.Elem()
	}
	named, isNamed := recvType.(*types.Named)
	if !isNamed {
		return "", nil, false, false
	}
	switch named.Obj().Name() {
	case "Encoder":
		if fn.Name() == "Encode" && len(call.Args) >= 1 {
			return "MarshalJSON", call.Args[0], false, true
		}
	case "Decoder":
		if fn.Name() == "Decode" && len(call.Args) >= 1 {
			return "UnmarshalJSON", call.Args[0], true, true
		}
	}
	return "", nil, false, false
}

func inspectJSONType(r *invariants.Run, call *ast.CallExpr, t types.Type, addressable bool, methodName string, visited map[types.Type]bool) {
	if t == nil {
		return
	}
	t = types.Unalias(t)
	if visited[t] {
		return
	}
	visited[t] = true

	switch u := t.(type) {
	case *types.Pointer:
		inspectJSONType(r, call, u.Elem(), true, methodName, visited)
		return
	case *types.Slice:
		inspectJSONType(r, call, u.Elem(), true, methodName, visited)
		return
	case *types.Array:
		inspectJSONType(r, call, u.Elem(), addressable, methodName, visited)
		return
	case *types.Map:
		inspectJSONType(r, call, u.Elem(), false, methodName, visited)
		return
	}

	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return
	}

	ownFields := ownJSONFields(st)
	if len(ownFields) > 0 && hasPromotedJSONMethod(t, addressable, methodName) {
		r.ReportAt(call.Pos(), "type %s inherits %s from an embedded type and hides its own JSON fields (%s)",
			types.TypeString(t, nil), methodName, strings.Join(ownFields, ", "))
		return
	}

	// If the struct has its own MarshalJSON/UnmarshalJSON, encoding/json delegates
	// to that method rather than walking its fields automatically.
	if hasDirectJSONMethod(t, addressable, methodName) {
		return
	}

	for i := range st.NumFields() {
		f := st.Field(i)
		if !f.Exported() && !f.Embedded() {
			continue
		}
		if jsonTagIgnored(st.Tag(i)) {
			continue
		}
		inspectJSONType(r, call, f.Type(), addressable, methodName, visited)
	}
}

func ownJSONFields(st *types.Struct) []string {
	var out []string
	for i := range st.NumFields() {
		f := st.Field(i)
		if f.Embedded() || !f.Exported() {
			continue
		}
		if jsonTagIgnored(st.Tag(i)) {
			continue
		}
		out = append(out, f.Name())
	}
	return out
}

func jsonTagIgnored(rawTag string) bool {
	return reflect.StructTag(rawTag).Get("json") == "-"
}

func hasPromotedJSONMethod(t types.Type, addressable bool, methodName string) bool {
	obj, index, _ := types.LookupFieldOrMethod(t, addressable, nil, methodName)
	if obj == nil || len(index) <= 1 {
		return false
	}
	return matchesJSONMethodSignature(obj, methodName)
}

func hasDirectJSONMethod(t types.Type, addressable bool, methodName string) bool {
	obj, index, _ := types.LookupFieldOrMethod(t, addressable, nil, methodName)
	if obj == nil || len(index) != 1 {
		return false
	}
	return matchesJSONMethodSignature(obj, methodName)
}

func matchesJSONMethodSignature(obj types.Object, methodName string) bool {
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return false
	}
	switch methodName {
	case "MarshalJSON":
		return sig.Params().Len() == 0 &&
			sig.Results().Len() == 2 &&
			isByteSlice(sig.Results().At(0).Type()) &&
			isErrorType(sig.Results().At(1).Type())
	case "UnmarshalJSON":
		return sig.Params().Len() == 1 &&
			isByteSlice(sig.Params().At(0).Type()) &&
			sig.Results().Len() == 1 &&
			isErrorType(sig.Results().At(0).Type())
	default:
		return false
	}
}

func isByteSlice(t types.Type) bool {
	sl, ok := types.Unalias(t).(*types.Slice)
	if !ok {
		return false
	}
	b, ok := types.Unalias(sl.Elem()).(*types.Basic)
	return ok && b.Kind() == types.Uint8
}

func isErrorType(t types.Type) bool {
	return types.Identical(t, types.Universe.Lookup("error").Type())
}
