// Package enumclosure holds the invariants that close a declared vocabulary over
// its uses: every value is registered where the host enumerates it and
// emitted where the host produces it.
package enumclosure

import (
	"go/ast"
	"go/constant"
	"go/types"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family is the enum-closure rule table.
var Family = invariants.Family{Name: "enum-closure", Invariants: []invariants.Invariant{
	discoveryRule,
	discoveryDispatchRule,
	emitDoorRule,
	{Name: "extension-diagnostics-are-registered-and-graded", Claim: "Each Diag* constant is listed in allDiagnosticCodes and graded in diagnosticSeverity, or it silently defaults to error; the registry lists only declared constants.", Anchors: []invariants.Anchor{invariants.Decl("internal/extpacks", "allDiagnosticCodes"), invariants.Decl("internal/extpacks", "diagnosticSeverity")}, Check: extensionDiagnosticsRegisteredAndGraded},
	{Name: "worker-promote-outcomes-are-emitted", Claim: "Every WorkerPromotePathOutcome value is produced by the worker package.", Anchors: []invariants.Anchor{invariants.Decl("pkg/api", "WorkerPromotePathOutcome")}, Check: workerPromoteOutcomesAreEmitted},
	{Name: "worker-promote-reasons-are-referenced", Claim: "Every WorkerPromoteReason code is referenced by worker or session code.", Anchors: []invariants.Anchor{invariants.Package("pkg/api")}, Check: workerPromoteReasonsAreReferenced},
	approvalGrantCategoriesRule,
	executionCapabilitiesRule,
	approvalTargetKindsRule,
	verificationVocabularyRule,
	objectsNotKeptRule,
}}

// consts returns the constants of a package that keep selects, by name.
func consts(r *invariants.Run, dir string, keep func(*types.Const) bool) map[string]*types.Const {
	scope := r.TypedPackage(dir).Types.Scope()
	out := map[string]*types.Const{}
	for _, name := range scope.Names() {
		if c, ok := scope.Lookup(name).(*types.Const); ok && keep(c) {
			out[name] = c
		}
	}
	r.Expect(len(out), "constants in "+dir)
	return out
}

func typedConsts(r *invariants.Run, dir, typeName string) map[string]*types.Const {
	named, ok := r.TypedPackage(dir).Types.Scope().Lookup(typeName).(*types.TypeName)
	if !ok {
		r.Fatalf("%s.%s is not a type in the typed package", dir, typeName)
	}
	return consts(r, dir, func(c *types.Const) bool {
		return types.Identical(c.Type(), named.Type())
	})
}

// stringEnumValues returns named string constants of the declared type, keyed
// by value. A second name for an existing value must be an explicit policy choice.
func stringEnumValues(r *invariants.Run, dir, typeName string) map[string]string {
	return stringConstValues(r, dir, typedConsts(r, dir, typeName))
}
func stringConstValues(r *invariants.Run, dir string, selected map[string]*types.Const) map[string]string {
	values := make(map[string]string, len(selected))
	for _, name := range sortedKeys(selected) {
		c := selected[name]
		if c.Val().Kind() != constant.String {
			r.ReportAt(c.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(c.Pos())}, "%s.%s must have a string value", dir, name)
			continue
		}
		value := constant.StringVal(c.Val())
		if previous, duplicate := values[value]; duplicate {
			r.ReportAt(c.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(c.Pos())}, "%s.%s duplicates %s with value %q", dir, name, previous, value)
		}
		values[value] = name
	}
	return values
}

// referenced reports the constants of want that production code below dirs
// refers to.
func referenced(r *invariants.Run, want map[string]*types.Const, dirs ...string) map[string]bool {
	targets := make([]invariants.Identity, 0, len(want))
	for _, name := range sortedKeys(want) {
		if id, _, ok := invariants.IdentityOf(want[name]); ok {
			targets = append(targets, id)
		}
	}
	used := map[string]bool{}
	if len(targets) == 0 {
		return used
	}
	for _, pkg := range r.TypedPackages(dirs...) {
		for _, f := range pkg.Files {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				used[ref.Object.Name] = true
			}, targets...)
		}
	}
	return used
}

// Each Diag* constant is listed in allDiagnosticCodes and graded in
// diagnosticSeverity, or it silently defaults to error; the registry lists
// only declared constants.
func extensionDiagnosticsRegisteredAndGraded(r *invariants.Run) {
	declared := consts(r, "internal/extpacks", func(c *types.Const) bool { return strings.HasPrefix(c.Name(), "Diag") })
	registered := identsIn(r.Declaration("internal/extpacks", "allDiagnosticCodes").Node, false)
	graded := identsIn(r.Declaration("internal/extpacks", "diagnosticSeverity").Node, true)
	r.Expect(len(registered), "allDiagnosticCodes entries")
	r.Expect(len(graded), "diagnosticSeverity rows")
	for _, name := range sortedKeys(declared) {
		if !slices.Contains(registered, name) {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s is declared but missing from allDiagnosticCodes", name)
		}
		if !slices.Contains(graded, name) {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s has no diagnosticSeverity row, so it defaults to error", name)
		}
	}
	for _, name := range registered {
		if declared[name] == nil {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "allDiagnosticCodes lists %s, which is not a declared diagnostic constant", name)
		}
	}
}

// identsIn lists the identifier elements of a composite literal, or its
// identifier keys.
func identsIn(node ast.Node, keys bool) []string {
	var out []string
	ast.Inspect(node, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok && keys {
				elt = kv.Key
			}
			if id, ok := elt.(*ast.Ident); ok {
				out = append(out, id.Name)
			}
		}
		return false
	})
	return out
}

// Every WorkerPromotePathOutcome value is produced by the worker package.
func workerPromoteOutcomesAreEmitted(r *invariants.Run) {
	declared := consts(r, "pkg/api", func(c *types.Const) bool {
		named, ok := c.Type().(*types.Named)
		return ok && named.Obj().Name() == "WorkerPromotePathOutcome"
	})
	used := referenced(r, declared, "internal/worker")
	for _, name := range sortedKeys(declared) {
		if !used[name] {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "api.%s is never produced in internal/worker; emit it from a production path or remove it", name)
		}
	}
}

// Every WorkerPromoteReason code is referenced by worker or session code.
func workerPromoteReasonsAreReferenced(r *invariants.Run) {
	declared := consts(r, "pkg/api", func(c *types.Const) bool {
		return strings.HasPrefix(c.Name(), "WorkerPromoteReason")
	})
	used := referenced(r, declared, "internal/worker", "internal/session")
	for _, name := range sortedKeys(declared) {
		if !used[name] {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "api.%s is never referenced in worker or session production code", name)
		}
	}
}

func sortedKeys[K ~string, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
