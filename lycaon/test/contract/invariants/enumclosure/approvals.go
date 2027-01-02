package enumclosure

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var (
	approvalGrantCategoriesRule = invariants.Invariant{
		Name:  "approval-grant-categories-are-registered",
		Claim: "Every approval grant category is declared once in the registry, and every wire category has a host declaration.",
		Anchors: []invariants.Anchor{
			invariants.Decl("internal/hitl", "approvalGrantCategoryRegistry"),
			invariants.Decl("internal/hitl", "ApprovalGrantCategory"),
			invariants.Decl("pkg/api", "ApprovalGrantCategory"),
		},
		Check: approvalGrantCategoriesAreRegistered,
	}
	executionCapabilitiesRule = invariants.Invariant{
		Name:  "execution-capabilities-are-registered",
		Claim: "Every execution capability is registered, and the registry names only declared capabilities.",
		Anchors: []invariants.Anchor{
			invariants.Decl("internal/hitl", "executionCapabilityRegistry"),
			invariants.Decl("internal/hitl", "ExecutionCapability"),
		},
		Check: executionCapabilitiesAreRegistered,
	}
	approvalTargetKindsRule = invariants.Invariant{
		Name:  "approval-target-kinds-are-registered",
		Claim: "Every approval target kind is registered, and the registry names only declared kinds.",
		Anchors: []invariants.Anchor{
			invariants.Decl("internal/hitl", "approvalTargetRegistry"),
			invariants.Decl("pkg/api", "ApprovalTargetKind"),
		},
		Check: approvalTargetKindsAreRegistered,
	}
)

func approvalGrantCategoriesAreRegistered(r *invariants.Run) {
	declared := typedConsts(r, "internal/hitl", "ApprovalGrantCategory")
	registered := fieldIdentsInSlice(r, r.Declaration("internal/hitl", "approvalGrantCategoryRegistry").Node, "Category")
	r.Expect(len(registered), "approvalGrantCategoryRegistry entries")
	compareConstRegistrationBothWays(r, "internal/hitl", "approvalGrantCategoryRegistry", declared, registered)

	declaredValues := stringConstValues(r, "internal/hitl", declared)
	wireValues := stringEnumValues(r, "pkg/api", "ApprovalGrantCategory")
	for _, value := range sortedKeys(wireValues) {
		if _, ok := declaredValues[value]; !ok {
			r.ReportAt(wireValues[value].Pos(), invariants.ID{Call: "check", Finding: "violation", Key: wireValues[value].Name()}, "pkg/api.%s (%q) has no matching ApprovalGrantCategory declaration in internal/hitl", wireValues[value].Name(), value)
		}
	}
}

// Every ExecutionCapability constant in internal/hitl is registered in
// executionCapabilityRegistry and vice versa.
func executionCapabilitiesAreRegistered(r *invariants.Run) {
	declared := typedConsts(r, "internal/hitl", "ExecutionCapability")
	registered := fieldIdentsInSlice(r, r.Declaration("internal/hitl", "executionCapabilityRegistry").Node, "Capability")
	r.Expect(len(registered), "executionCapabilityRegistry entries")
	compareConstRegistrationBothWays(r, "internal/hitl", "executionCapabilityRegistry", declared, registered)
}

// Every ApprovalTargetKind constant in pkg/api is registered in
// internal/hitl.approvalTargetRegistry and vice versa.
func approvalTargetKindsAreRegistered(r *invariants.Run) {
	declared := typedConsts(r, "pkg/api", "ApprovalTargetKind")
	registered := fieldIdentsInSlice(r, r.Declaration("internal/hitl", "approvalTargetRegistry").Node, "Kind")
	r.Expect(len(registered), "approvalTargetRegistry entries")
	compareConstRegistrationBothWays(r, "pkg/api", "internal/hitl.approvalTargetRegistry", declared, registered)
}

func compareConstRegistrationBothWays(r *invariants.Run, pkgDir, registryName string, declared map[string]*types.Const, registered []*ast.Ident) {
	seen := map[string]bool{}
	for _, id := range registered {
		name := id.Name
		if seen[name] {
			r.ReportAt(id.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s.%s lists %s more than once", pkgDir, registryName, name)
		}
		seen[name] = true
		if declared[name] == nil {
			r.ReportAt(id.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s.%s lists %s, which is not a declared constant", pkgDir, registryName, name)
		}
	}
	for _, name := range sortedKeys(declared) {
		if !seen[name] {
			r.ReportAt(declared[name].Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s.%s is declared but missing from %s", pkgDir, name, registryName)
		}
	}
}

// fieldIdentsInSlice extracts identifier values assigned to fieldName inside
// struct elements of a slice composite literal.
func fieldIdentsInSlice(r *invariants.Run, node ast.Node, fieldName string) []*ast.Ident {
	var out []*ast.Ident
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
				r.ReportAt(elt.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: fieldName}, "expected a registry literal with %s", fieldName)
				continue
			}
			start := len(out)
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
					out = append(out, val)
				case *ast.SelectorExpr:
					out = append(out, val.Sel)
				}
			}
			if len(out) == start {
				r.ReportAt(item.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: fieldName}, "expected a named constant for %s", fieldName)
			}
		}
		return false
	})
	return out
}
