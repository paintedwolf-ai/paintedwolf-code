package gosafety

import (
	"go/ast"
	"go/types"
	"reflect"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

type visitKey struct {
	t           types.Type
	addressable bool
}

// embeddedJSONMarshalerNeverHidesStructFields checks that no struct with
// exported JSON fields of its own (or promoted from another embedded struct)
// inherits MarshalJSON or UnmarshalJSON solely from an embedded type.
//
// It inspects both:
//  1. Struct type declarations (named and anonymous) that carry explicit
//     non-ignored json tags, which catches structs passed through any-taking
//     JSON helpers as well as direct encoding/json calls.
//  2. Direct encoding/json Marshal/MarshalIndent/Encoder.Encode and
//     Unmarshal/Decoder.Decode calls, which also catches untagged structs.
func embeddedJSONMarshalerNeverHidesStructFields(r *invariants.Run) {
	checked := 0
	reportedTypes := map[types.Type]bool{}

	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for _, file := range pkg.Syntax() {
			namedStructs := map[*ast.StructType]*ast.Ident{}
			ast.Inspect(file, func(n ast.Node) bool {
				if spec, ok := n.(*ast.TypeSpec); ok {
					if st, ok := spec.Type.(*ast.StructType); ok {
						namedStructs[st] = spec.Name
					}
				}
				return true
			})

			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.StructType:
					checked++
					checkStructDecl(r, pkg, node, namedStructs[node], reportedTypes)
				case *ast.CallExpr:
					methodName, argExpr, addressable, ok := jsonCallTarget(pkg, node)
					if !ok {
						return true
					}
					checked++
					argType := pkg.Info.TypeOf(argExpr)
					if argType == nil {
						return true
					}
					visited := map[visitKey]bool{}
					inspectJSONType(r, node, argType, addressable, methodName, visited, reportedTypes)
				}
				return true
			})
		}
	}
	r.Expect(checked, "struct declarations and encoding/json calls inspected")
}

func checkStructDecl(r *invariants.Run, pkg *invariants.TypedPackage, stNode *ast.StructType, name *ast.Ident, reported map[types.Type]bool) {
	var t types.Type
	pos := stNode.Pos()
	if name != nil {
		pos = name.Pos()
		if obj := pkg.Info.Defs[name]; obj != nil {
			t = obj.Type()
		}
	}
	if t == nil {
		t = pkg.Info.TypeOf(stNode)
	}
	if t == nil {
		return
	}
	t = types.Unalias(t)
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return
	}
	for _, methodName := range []string{"MarshalJSON", "UnmarshalJSON"} {
		supplierIdx, ok := promotedJSONMethodField(t, true, methodName)
		if !ok {
			continue
		}
		hidden := hiddenJSONFields(st, supplierIdx, true)
		if len(hidden) == 0 {
			continue
		}
		reported[t] = true
		r.ReportAt(pos, "type %s inherits %s from an embedded type and hides its own JSON fields (%s)",
			types.TypeString(t, nil), methodName, strings.Join(hidden, ", "))
	}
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

func inspectJSONType(r *invariants.Run, call *ast.CallExpr, t types.Type, addressable bool, methodName string, visited map[visitKey]bool, reported map[types.Type]bool) {
	if t == nil {
		return
	}
	t = types.Unalias(t)
	key := visitKey{t: t, addressable: addressable}
	if visited[key] {
		return
	}
	visited[key] = true

	switch u := t.(type) {
	case *types.Pointer:
		inspectJSONType(r, call, u.Elem(), true, methodName, visited, reported)
		return
	case *types.Slice:
		inspectJSONType(r, call, u.Elem(), true, methodName, visited, reported)
		return
	case *types.Array:
		inspectJSONType(r, call, u.Elem(), addressable, methodName, visited, reported)
		return
	case *types.Map:
		inspectJSONType(r, call, u.Elem(), false, methodName, visited, reported)
		return
	}

	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return
	}

	if supplierIdx, ok := promotedJSONMethodField(t, addressable, methodName); ok {
		hidden := hiddenJSONFields(st, supplierIdx, false)
		if len(hidden) > 0 && !reported[t] {
			r.ReportAt(call.Pos(), "type %s inherits %s from an embedded type and hides its own JSON fields (%s)",
				types.TypeString(t, nil), methodName, strings.Join(hidden, ", "))
		}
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
		inspectJSONType(r, call, f.Type(), addressable, methodName, visited, reported)
	}
}

// hiddenJSONFields returns exported JSON field names on st (either declared
// directly on st or promoted from an embedded struct other than supplierIdx)
// that would be hidden by the promoted JSON method on field supplierIdx.
func hiddenJSONFields(st *types.Struct, supplierIdx int, requireTag bool) []string {
	var out []string
	seen := map[*types.Struct]bool{st: true}
	for i := range st.NumFields() {
		if i == supplierIdx {
			continue
		}
		f := st.Field(i)
		tag := st.Tag(i)
		if jsonTagIgnored(tag) {
			continue
		}
		if !f.Embedded() {
			if !f.Exported() {
				continue
			}
			if requireTag && !hasExplicitJSONTag(tag) {
				continue
			}
			out = append(out, f.Name())
			continue
		}
		// Another embedded struct alongside the supplier can also contribute
		// exported JSON fields that get hidden by the supplier's method.
		ft := types.Unalias(f.Type())
		if ptr, ok := ft.(*types.Pointer); ok {
			ft = types.Unalias(ptr.Elem())
		}
		if emb, ok := ft.Underlying().(*types.Struct); ok {
			collectEmbeddedJSONFields(emb, requireTag, seen, &out)
		}
	}
	return out
}

func collectEmbeddedJSONFields(st *types.Struct, requireTag bool, seen map[*types.Struct]bool, out *[]string) {
	if seen[st] {
		return
	}
	seen[st] = true
	for i := range st.NumFields() {
		f := st.Field(i)
		tag := st.Tag(i)
		if jsonTagIgnored(tag) {
			continue
		}
		if !f.Embedded() {
			if !f.Exported() {
				continue
			}
			if requireTag && !hasExplicitJSONTag(tag) {
				continue
			}
			*out = append(*out, f.Name())
			continue
		}
		ft := types.Unalias(f.Type())
		if ptr, ok := ft.(*types.Pointer); ok {
			ft = types.Unalias(ptr.Elem())
		}
		if emb, ok := ft.Underlying().(*types.Struct); ok {
			collectEmbeddedJSONFields(emb, requireTag, seen, out)
		}
	}
}

func hasExplicitJSONTag(rawTag string) bool {
	name, _, _ := strings.Cut(reflect.StructTag(rawTag).Get("json"), ",")
	return name != "" && name != "-"
}

func jsonTagIgnored(rawTag string) bool {
	return reflect.StructTag(rawTag).Get("json") == "-"
}

// promotedJSONMethodField reports whether t inherits methodName solely from an
// embedded field (len(index) > 1), returning the top-level field index that
// supplies it.
func promotedJSONMethodField(t types.Type, addressable bool, methodName string) (int, bool) {
	obj, index, _ := types.LookupFieldOrMethod(t, addressable, nil, methodName)
	if obj == nil || len(index) <= 1 {
		return -1, false
	}
	if !matchesJSONMethodSignature(obj, methodName) {
		return -1, false
	}
	return index[0], true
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
