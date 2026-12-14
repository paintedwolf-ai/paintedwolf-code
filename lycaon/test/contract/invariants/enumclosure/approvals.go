package enumclosure

import (
	"go/ast"
	"go/constant"
	"go/types"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var (
	approvalGrantCategoriesRule = invariants.Invariant{
		Name: "approval-grant-categories-are-registered",
		Anchors: []invariants.Anchor{
			invariants.Decl("internal/hitl", "approvalGrantCategoryRegistry"),
			invariants.Decl("pkg/api", "ApprovalGrantCategory"),
		},
		Check: approvalGrantCategoriesAreRegistered,
	}
	executionCapabilitiesRule = invariants.Invariant{
		Name: "execution-capabilities-are-registered",
		Anchors: []invariants.Anchor{
			invariants.Decl("internal/hitl", "executionCapabilityRegistry"),
			invariants.Decl("internal/hitl", "ExecutionCapability"),
		},
		Check: executionCapabilitiesAreRegistered,
	}
	approvalTargetKindsRule = invariants.Invariant{
		Name: "approval-target-kinds-are-registered",
		Anchors: []invariants.Anchor{
			invariants.Decl("internal/hitl", "approvalTargetRegistry"),
			invariants.Decl("pkg/api", "ApprovalTargetKind"),
		},
		Check: approvalTargetKindsAreRegistered,
	}
)

// Every ApprovalGrantCategory* constant in internal/hitl is registered in
// approvalGrantCategoryRegistry and vice versa, and every wire
// api.ApprovalGrantCategory value is represented in the registry.
func approvalGrantCategoriesAreRegistered(r *invariants.Run) {
	declared := consts(r, "internal/hitl", func(c *types.Const) bool {
		return strings.HasPrefix(c.Name(), "ApprovalGrantCategory")
	})
	registered := fieldIdentsInSlice(r.Declaration("internal/hitl", "approvalGrantCategoryRegistry").Node, "Category")
	r.Expect(len(registered), "approvalGrantCategoryRegistry entries")
	compareConstRegistrationBothWays(r, "internal/hitl", "approvalGrantCategoryRegistry", declared, registered)

	declaredValues := map[string]string{}
	for _, name := range sortedKeys(declared) {
		if declared[name].Val().Kind() == constant.String {
			declaredValues[constant.StringVal(declared[name].Val())] = name
		}
	}
	wireValues := stringEnumValues(r, "pkg/api", "ApprovalGrantCategory")
	for _, value := range sortedKeys(wireValues) {
		if _, ok := declaredValues[value]; !ok {
			r.Report("pkg/api.%s (%q) has no matching ApprovalGrantCategory* declaration in internal/hitl", wireValues[value], value)
		}
	}
}

// Every ExecutionCapability constant in internal/hitl is registered in
// executionCapabilityRegistry and vice versa.
func executionCapabilitiesAreRegistered(r *invariants.Run) {
	named, ok := r.TypedPackage("internal/hitl").Types.Scope().Lookup("ExecutionCapability").(*types.TypeName)
	if !ok {
		r.Fatalf("internal/hitl.ExecutionCapability is not a type in the typed package")
	}
	declared := consts(r, "internal/hitl", func(c *types.Const) bool {
		return types.Identical(c.Type(), named.Type())
	})
	registered := fieldIdentsInSlice(r.Declaration("internal/hitl", "executionCapabilityRegistry").Node, "Capability")
	r.Expect(len(registered), "executionCapabilityRegistry entries")
	compareConstRegistrationBothWays(r, "internal/hitl", "executionCapabilityRegistry", declared, registered)
}

// Every ApprovalTargetKind constant in pkg/api is registered in
// internal/hitl.approvalTargetRegistry and vice versa.
func approvalTargetKindsAreRegistered(r *invariants.Run) {
	named, ok := r.TypedPackage("pkg/api").Types.Scope().Lookup("ApprovalTargetKind").(*types.TypeName)
	if !ok {
		r.Fatalf("pkg/api.ApprovalTargetKind is not a type in the typed package")
	}
	declared := consts(r, "pkg/api", func(c *types.Const) bool {
		return types.Identical(c.Type(), named.Type())
	})
	registered := fieldIdentsInSlice(r.Declaration("internal/hitl", "approvalTargetRegistry").Node, "Kind")
	r.Expect(len(registered), "approvalTargetRegistry entries")
	compareConstRegistrationBothWays(r, "pkg/api", "internal/hitl.approvalTargetRegistry", declared, registered)
}

func compareConstRegistrationBothWays(r *invariants.Run, pkgDir, registryName string, declared map[string]*types.Const, registered []string) {
	seen := map[string]bool{}
	for _, name := range registered {
		if seen[name] {
			r.Report("%s.%s lists %s more than once", pkgDir, registryName, name)
		}
		seen[name] = true
		if declared[name] == nil {
			r.Report("%s.%s lists %s, which is not a declared constant", pkgDir, registryName, name)
		}
	}
	for _, name := range sortedKeys(declared) {
		if !slices.Contains(registered, name) {
			r.Report("%s.%s is declared but missing from %s", pkgDir, name, registryName)
		}
	}
}

// fieldIdentsInSlice extracts identifier values assigned to fieldName inside
// struct elements of a slice composite literal.
func fieldIdentsInSlice(node ast.Node, fieldName string) []string {
	var out []string
	ast.Inspect(node, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if _, isSlice := lit.Type.(*ast.ArrayType); !isSlice {
			return true
		}
		for _, elt := range lit.Elts {
			item, ok := elt.(*ast.CompositeLit)
			if !ok {
				continue
			}
			for _, field := range item.Elts {
				kv, ok := field.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := kv.Key.(*ast.Ident)
				if !ok || key.Name != fieldName {
					continue
				}
				switch val := kv.Value.(type) {
				case *ast.Ident:
					out = append(out, val.Name)
				case *ast.SelectorExpr:
					out = append(out, val.Sel.Name)
				}
			}
		}
		return false
	})
	return out
}
