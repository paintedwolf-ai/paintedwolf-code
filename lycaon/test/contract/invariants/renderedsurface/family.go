// Package renderedsurface proves rendered-surface model-visibility invariants
// over the shared type-checked Go corpus.
package renderedsurface

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family is the rendered-surface invariant table.
var Family = invariants.Family{
	Name: "rendered-surface",
	Invariants: []invariants.Invariant{
		{
			Name:  "host-content-sources-are-declared",
			Claim: "Text the host adds to a message names a declared source, so its visibility to the model is decided in one place.",
			Anchors: []invariants.Anchor{
				invariants.Decl("pkg/api", "hostContentSources"),
				invariants.Func("pkg/api", "HostContentSourceModelVisible"),
				invariants.Func("internal/llm/transcript", "ProjectContentParts"),
			},
			Exempt: []invariants.Exemption{
				{Call: "check", Finding: "violation", Key: "pkg/api/message_provenance.go:NormalizeMessageProvenance", Reason: "NormalizeMessageProvenance trims whitespace on existing part.Source"},
				{Call: "check", Finding: "violation", Key: "internal/llm/transcript/command_result.go:projectCommandResult", Reason: "projectCommandResult writes tool-origin part.Source after checking Origin == MessageOriginTool"},
				{Call: "check", Finding: "violation", Key: "internal/llm/transcript/recall_text.go:recallParts", Reason: "recallParts writes tool-origin part.Source after projectSourceText checks Origin == MessageOriginTool"},
				{Call: "check", Finding: "violation", Key: "internal/llm/transcript/source_text.go:sourceParts", Reason: "sourceParts writes tool-origin part.Source after projectSourceText checks Origin == MessageOriginTool"},
			},
			Check: checkHostContentSourcesAreDeclared,
		},
		{
			Name:  "model-projected-writers-are-scoped",
			Claim: "Only the declared projection code marks request state as already projected for the model.",
			Anchors: []invariants.Anchor{
				invariants.Func("internal/llm/transcript", "ProjectFor"),
			},
			Check: checkModelProjectedWritersAreScoped,
		},
	},
}

type apiProvenanceTypes struct {
	pkg             *invariants.TypedPackage
	partType        *types.Named
	partSourceField *types.Var
	partOriginField *types.Var
	msgType         *types.Named
	stateType       *types.Named
	stateProjected  *types.Var
	hostOrigin      *types.Const
	nonHostOrigins  map[*types.Const]bool
	systemRole      *types.Const
	internalVis     *types.Const
	hostSources     map[*types.Const]bool
}

func resolveAPIProvenance(r *invariants.Run, prog *invariants.Program) apiProvenanceTypes {
	apiPath := r.Go().Module + "/pkg/api"
	apiPkg := prog.Packages[apiPath]
	if apiPkg == nil {
		r.Fatalf("package %s is missing from typed corpus", apiPath)
	}
	scope := apiPkg.Types.Scope()

	framePath := r.Go().Module + "/pkg/requestframe"
	framePkg := prog.Packages[framePath]
	if framePkg == nil {
		r.Fatalf("package %s is missing from typed corpus", framePath)
	}
	stateType := mustNamedStruct(r, framePkg.Types.Scope(), "State")

	partType := mustNamedStruct(r, scope, "MessageContentPart")
	msgType := mustNamedStruct(r, scope, "Message")

	out := apiProvenanceTypes{
		pkg:             apiPkg,
		partType:        partType,
		partSourceField: mustStructField(r, partType, "Source"),
		partOriginField: mustStructField(r, partType, "Origin"),
		msgType:         msgType,
		stateType:       stateType,
		stateProjected:  mustStructField(r, stateType, "ModelProjected"),
		hostOrigin:      mustConst(r, scope, "MessageOriginHost"),
		nonHostOrigins:  map[*types.Const]bool{},
		hostSources:     map[*types.Const]bool{},
	}
	if obj, ok := scope.Lookup("MessageRoleSystem").(*types.Const); ok {
		out.systemRole = obj
	}
	if obj, ok := scope.Lookup("MessageVisibilityInternal").(*types.Const); ok {
		out.internalVis = obj
	}

	originNamed := mustNamed(r, scope, "MessageOrigin")
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok {
			continue
		}
		if basic, ok := c.Type().Underlying().(*types.Basic); ok && strings.HasPrefix(name, "ContentSource") && basic.Info()&types.IsString != 0 {
			out.hostSources[c] = true
		}
		if c != out.hostOrigin && types.Identical(c.Type(), originNamed) {
			out.nonHostOrigins[c] = true
		}
	}
	if len(out.hostSources) == 0 {
		r.Fatalf("pkg/api declares no ContentSource* constants")
	}
	return out
}

func checkHostContentSourcesAreDeclared(r *invariants.Run) {
	prog := r.Types()
	prov := resolveAPIProvenance(r, prog)
	checkHostSourceRegistryParity(r, prov)

	checked := 0
	for _, pkgPath := range prog.Order {
		pkg := prog.Packages[pkgPath]
		for _, syntax := range pkg.Syntax() {
			rel := relPath(r, prog.Fset, syntax.Pos())
			if strings.Contains(filepath.Base(rel), ".generated.") {
				continue
			}
			checked += scanFileForHostSources(r, pkg, syntax, rel, prov)
		}
	}
	r.Expect(checked, "MessageContentPart source checks")
}

func checkHostSourceRegistryParity(r *invariants.Run, prov apiProvenanceTypes) {
	registered := map[*types.Const]bool{}
	for _, syntax := range prov.pkg.Syntax() {
		ast.Inspect(syntax, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, name := range vs.Names {
				if name.Name != "hostContentSources" || i >= len(vs.Values) {
					continue
				}
				ast.Inspect(vs.Values[i], func(sub ast.Node) bool {
					id, ok := sub.(*ast.Ident)
					if !ok {
						return true
					}
					if c, ok := prov.pkg.Info.Uses[id].(*types.Const); ok && prov.hostSources[c] {
						registered[c] = true
					}
					return true
				})
			}
			return true
		})
	}
	for c := range prov.hostSources {
		if !registered[c] {
			r.ReportAt(c.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: c.Name()}, "pkg/api declares %s without registering it in hostContentSources", c.Name())
		}
	}
}

func scanFileForHostSources(
	r *invariants.Run,
	pkg *invariants.TypedPackage,
	syntax *ast.File,
	rel string,
	prov apiProvenanceTypes,
) int {
	checked := 0
	var stack []ast.Node
	ast.Inspect(syntax, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		stack = append(stack, n)

		switch node := n.(type) {
		case *ast.CompositeLit:
			if !isPartType(pkg.Info.TypeOf(node), prov.partType) {
				return true
			}
			checked++
			checkPartCompositeLit(r, pkg, node, stack, rel, prov)
		case *ast.AssignStmt:
			if checkPartSourceAssignment(r, pkg, node, stack, rel, prov) {
				checked++
			}
		}
		return true
	})
	return checked
}

func checkPartCompositeLit(
	r *invariants.Run,
	pkg *invariants.TypedPackage,
	lit *ast.CompositeLit,
	stack []ast.Node,
	rel string,
	prov apiProvenanceTypes,
) {
	var originExpr, sourceExpr ast.Expr
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "Origin":
			originExpr = kv.Value
		case "Source":
			sourceExpr = kv.Value
		}
	}
	if sourceExpr == nil || isEmptyStringConst(pkg.Info, sourceExpr) {
		return
	}
	// Non-host origins (attachment, retrieval, tool, peer_agent, user, model, project)
	// may use dynamic or domain-specific source labels.
	if originExpr != nil && isKnownNonHostOrigin(pkg.Info, originExpr, prov) {
		return
	}
	var isHost bool
	if originExpr != nil {
		isHost = isConstUse(pkg.Info, originExpr, prov.hostOrigin)
	} else {
		isHost = enclosingMessageIsHost(pkg.Info, stack, prov)
	}
	if !isHost {
		return
	}
	if !isDeclaredHostSourceExpr(pkg.Info, sourceExpr, prov.hostSources) {
		r.ReportAt(sourceExpr.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: enclosingFuncKey(rel, stack)}, "host-origin MessageContentPart.Source must use a declared pkg/api ContentSource* constant")
	}
}

func checkPartSourceAssignment(
	r *invariants.Run,
	pkg *invariants.TypedPackage,
	stmt *ast.AssignStmt,
	stack []ast.Node,
	rel string,
	prov apiProvenanceTypes,
) bool {
	matched := false
	for i, lhs := range stmt.Lhs {
		sel, ok := lhs.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		selection := pkg.Info.Selections[sel]
		if selection == nil || selection.Obj() != prov.partSourceField {
			continue
		}
		matched = true
		if i >= len(stmt.Rhs) {
			continue
		}
		rhs := stmt.Rhs[i]
		if isEmptyStringConst(pkg.Info, rhs) || isDeclaredHostSourceExpr(pkg.Info, rhs, prov.hostSources) {
			continue
		}
		if recvHasNonHostOriginInFunc(pkg.Info, sel.X, stack, prov) {
			continue
		}
		r.ReportAt(rhs.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: enclosingFuncKey(rel, stack)}, "MessageContentPart.Source assignment must use a declared pkg/api ContentSource* constant unless receiver origin is non-host")
	}
	return matched
}

func checkModelProjectedWritersAreScoped(r *invariants.Run) {
	prog := r.Types()
	prov := resolveAPIProvenance(r, prog)
	allowedPkgs := map[string]bool{
		r.Go().Module + "/internal/llm/transcript":  true,
		r.Go().Module + "/internal/llm/compaction":  true,
		r.Go().Module + "/internal/session/history": true,
	}

	checked := 0
	for _, pkgPath := range prog.Order {
		if allowedPkgs[pkgPath] {
			checked++
			continue
		}
		pkg := prog.Packages[pkgPath]
		for fileIndex, syntax := range pkg.Syntax() {
			rel := relPath(r, prog.Fset, syntax.Pos())
			if strings.Contains(filepath.Base(rel), ".generated.") {
				continue
			}
			ast.Inspect(syntax, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CompositeLit:
					if !isSameNamed(pkg.Info.TypeOf(node), prov.stateType) {
						return true
					}
					for _, elt := range node.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						key, ok := kv.Key.(*ast.Ident)
						if !ok || key.Name != "ModelProjected" {
							continue
						}
						if !isBoolConst(pkg.Info, kv.Value, false) {
							r.ReportAt(kv.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: pkg.Files[fileIndex].Site(kv.Pos())}, "requestframe.State.ModelProjected may only be set by declared projection writers")
						}
					}
				case *ast.AssignStmt:
					for i, lhs := range node.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok {
							continue
						}
						selection := pkg.Info.Selections[sel]
						if selection == nil || selection.Obj() != prov.stateProjected {
							continue
						}
						if i < len(node.Rhs) && isBoolConst(pkg.Info, node.Rhs[i], false) {
							continue
						}
						r.ReportAt(lhs.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: pkg.Files[fileIndex].Site(lhs.Pos())}, "requestframe.State.ModelProjected may only be assigned by declared projection writers")
					}
				}
				return true
			})
		}
	}
	r.Expect(checked, "declared ModelProjected owner packages")
}

func enclosingMessageIsHost(info *types.Info, stack []ast.Node, prov apiProvenanceTypes) bool {
	for i := len(stack) - 2; i >= 0; i-- {
		lit, ok := stack[i].(*ast.CompositeLit)
		if !ok || !isSameNamed(info.TypeOf(lit), prov.msgType) {
			continue
		}
		var originExpr, roleExpr, visExpr ast.Expr
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok {
				continue
			}
			switch key.Name {
			case "Origin":
				originExpr = kv.Value
			case "Role":
				roleExpr = kv.Value
			case "Visibility":
				visExpr = kv.Value
			}
		}
		if originExpr != nil {
			return isConstUse(info, originExpr, prov.hostOrigin)
		}
		if prov.systemRole != nil && isConstUse(info, roleExpr, prov.systemRole) {
			return true
		}
		if prov.internalVis != nil && isConstUse(info, visExpr, prov.internalVis) {
			return true
		}
		return false
	}
	return false
}

func recvHasNonHostOriginInFunc(info *types.Info, recv ast.Expr, stack []ast.Node, prov apiProvenanceTypes) bool {
	recvIdent, ok := recv.(*ast.Ident)
	if !ok {
		return false
	}
	recvObj := info.Uses[recvIdent]
	if recvObj == nil {
		return false
	}
	var fnBody ast.Node
	for i := len(stack) - 1; i >= 0; i-- {
		switch fn := stack[i].(type) {
		case *ast.FuncDecl:
			fnBody = fn.Body
		case *ast.FuncLit:
			fnBody = fn.Body
		}
		if fnBody != nil {
			break
		}
	}
	if fnBody == nil {
		return false
	}
	foundNonHost := false
	foundHost := false
	ast.Inspect(fnBody, func(n ast.Node) bool {
		node, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, lhs := range node.Lhs {
			if i >= len(node.Rhs) {
				continue
			}
			// Case 1: part.Origin = api.MessageOriginAttachment
			if sel, ok := lhs.(*ast.SelectorExpr); ok {
				selection := info.Selections[sel]
				if selection != nil && selection.Obj() == prov.partOriginField {
					if id, ok := sel.X.(*ast.Ident); ok && info.Uses[id] == recvObj {
						if isKnownNonHostOrigin(info, node.Rhs[i], prov) {
							foundNonHost = true
						} else {
							foundHost = true
						}
					}
				}
			}
			// Case 2: part := api.MessageContentPart{Origin: api.MessageOriginAttachment}
			if id, ok := lhs.(*ast.Ident); ok && (info.Defs[id] == recvObj || info.Uses[id] == recvObj) {
				if lit, ok := node.Rhs[i].(*ast.CompositeLit); ok && isPartType(info.TypeOf(lit), prov.partType) {
					for _, elt := range lit.Elts {
						if kv, ok := elt.(*ast.KeyValueExpr); ok {
							if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Origin" {
								if isKnownNonHostOrigin(info, kv.Value, prov) {
									foundNonHost = true
								} else {
									foundHost = true
								}
							}
						}
					}
				}
			}
		}
		return true
	})
	return foundNonHost && !foundHost
}

func isPartType(t types.Type, partType *types.Named) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	return isSameNamed(t, partType)
}

func isSameNamed(t types.Type, target *types.Named) bool {
	if t == nil || target == nil {
		return false
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	return ok && named.Obj() == target.Obj()
}

func isDeclaredHostSourceExpr(info *types.Info, expr ast.Expr, declared map[*types.Const]bool) bool {
	obj := usedConst(info, expr)
	return obj != nil && declared[obj]
}

func isKnownNonHostOrigin(info *types.Info, expr ast.Expr, prov apiProvenanceTypes) bool {
	obj := usedConst(info, expr)
	return obj != nil && prov.nonHostOrigins[obj]
}

func isConstUse(info *types.Info, expr ast.Expr, target *types.Const) bool {
	if expr == nil || target == nil {
		return false
	}
	return usedConst(info, expr) == target
}

func usedConst(info *types.Info, expr ast.Expr) *types.Const {
	switch e := expr.(type) {
	case *ast.Ident:
		c, _ := info.Uses[e].(*types.Const)
		return c
	case *ast.SelectorExpr:
		c, _ := info.Uses[e.Sel].(*types.Const)
		return c
	case *ast.ParenExpr:
		return usedConst(info, e.X)
	default:
		return nil
	}
}

func isEmptyStringConst(info *types.Info, expr ast.Expr) bool {
	tv, ok := info.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return false
	}
	return constant.StringVal(tv.Value) == ""
}

func isBoolConst(info *types.Info, expr ast.Expr, want bool) bool {
	tv, ok := info.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.Bool {
		return false
	}
	return constant.BoolVal(tv.Value) == want
}

func mustNamed(r *invariants.Run, scope *types.Scope, name string) *types.Named {
	obj := scope.Lookup(name)
	if obj == nil {
		r.Fatalf("pkg/api.%s is missing", name)
	}
	named, ok := types.Unalias(obj.Type()).(*types.Named)
	if !ok {
		r.Fatalf("pkg/api.%s is not a named type", name)
	}
	return named
}

func mustNamedStruct(r *invariants.Run, scope *types.Scope, name string) *types.Named {
	named := mustNamed(r, scope, name)
	if _, ok := named.Underlying().(*types.Struct); !ok {
		r.Fatalf("pkg/api.%s is not a struct", name)
	}
	return named
}

func mustStructField(r *invariants.Run, named *types.Named, fieldName string) *types.Var {
	st := named.Underlying().(*types.Struct)
	for i := range st.NumFields() {
		f := st.Field(i)
		if f.Name() == fieldName {
			return f
		}
	}
	r.Fatalf("pkg/api.%s has no field %s", named.Obj().Name(), fieldName)
	return nil
}

func mustConst(r *invariants.Run, scope *types.Scope, name string) *types.Const {
	obj := scope.Lookup(name)
	c, ok := obj.(*types.Const)
	if !ok {
		r.Fatalf("pkg/api.%s is not a constant", name)
	}
	return c
}

func enclosingFuncKey(rel string, stack []ast.Node) string {
	for i := len(stack) - 1; i >= 0; i-- {
		if fn, ok := stack[i].(*ast.FuncDecl); ok {
			return rel + ":" + invariants.FuncName(fn)
		}
	}
	return rel
}

func relPath(r *invariants.Run, fset *token.FileSet, pos token.Pos) string {
	file := fset.Position(pos).Filename
	rel, err := filepath.Rel(r.Go().ModuleDir, file)
	if err != nil {
		return filepath.ToSlash(file)
	}
	return filepath.ToSlash(rel)
}
