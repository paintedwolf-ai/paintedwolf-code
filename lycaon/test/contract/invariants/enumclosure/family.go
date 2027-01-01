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

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family is the enum-closure rule table.
var Family = invariants.Family{Name: "enum-closure", Invariants: []invariants.Invariant{
	discoveryRule,
	discoveryDispatchRule,
	emitDoorRule,
	{Name: "extension-diagnostics-are-registered-and-graded", Claim: "Every extension diagnostic has a registration and severity so clients can display it consistently.", Anchors: []invariants.Anchor{invariants.Decl("internal/extpacks", "allDiagnosticCodes"), invariants.Decl("internal/extpacks", "diagnosticSeverity")}, Check: extensionDiagnosticsRegisteredAndGraded},
	{Name: "worker-promote-outcomes-are-emitted", Claim: "Workers emit each declared promotion outcome so clients handle only reachable results.", Anchors: []invariants.Anchor{invariants.Decl("pkg/api", "WorkerPromotePathOutcome")}, Check: workerPromoteOutcomesAreEmitted},
	{Name: "worker-promote-reasons-are-referenced", Claim: "Worker or session code uses each promotion reason so the public vocabulary tracks real outcomes.", Anchors: []invariants.Anchor{invariants.Package("pkg/api")}, Check: workerPromoteReasonsAreReferenced},
	approvalGrantCategoriesRule,
	executionCapabilitiesRule,
	approvalTargetKindsRule,
	approvalSubjectKindsRule,
	verificationVocabularyRule,
	objectsNotKeptRule,
	refusalRecoveryRule,
	checkpointErrorsRule,
	commandEffectClassesRule,
	commandEffectSetsRule,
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
func stringEnumValues(r *invariants.Run, dir, typeName string) map[string]*types.Const {
	return stringConstValues(r, dir, typedConsts(r, dir, typeName))
}

func stringConstValues(r *invariants.Run, dir string, selected map[string]*types.Const) map[string]*types.Const {
	values := make(map[string]*types.Const, len(selected))
	for _, name := range sortedKeys(selected) {
		c := selected[name]
		if c.Val().Kind() != constant.String {
			r.ReportAt(c.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s.%s must have a string value", dir, name)
			continue
		}
		value := constant.StringVal(c.Val())
		if previous, duplicate := values[value]; duplicate {
			r.ReportAt(c.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s.%s duplicates %s with value %q", dir, name, previous.Name(), value)
		}
		values[value] = c
	}
	return values
}

func enumItems(values map[string]*types.Const) []snib.Item {
	var items []snib.Item
	for value, c := range values {
		items = append(items, snib.GoItem(value, c.Pos()))
	}
	return items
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
	var items []snib.Item
	for name, c := range declared {
		items = append(items, snib.GoItem(name, c.Pos()))
	}
	codes := snib.Side{Name: "declared diagnostics", Items: items}
	for _, name := range []string{"allDiagnosticCodes", "diagnosticSeverity"} {
		d := r.Declaration("internal/extpacks", name)
		var rows []snib.Item
		ast.Inspect(d.Node, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			for _, elt := range lit.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok && name == "diagnosticSeverity" {
					elt = kv.Key
				}
				id, ok := elt.(*ast.Ident)
				if !ok {
					r.ReportAt(elt.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "%s needs a named diagnostic", name)
					continue
				}
				rows = append(rows, snib.GoItem(id.Name, id.Pos()))
			}
			return false
		})
		r.ExactCoverage("diagnostics_"+strings.ToLower(name), codes, snib.Side{Name: name, Items: rows})
	}
}

// Every WorkerPromotePathOutcome value is produced by the worker package.
func workerPromoteOutcomesAreEmitted(r *invariants.Run) {
	declared := consts(r, "pkg/api", func(c *types.Const) bool {
		named, ok := c.Type().(*types.Named)
		return ok && named.Obj().Name() == "WorkerPromotePathOutcome"
	})
	// Reading a status in a comparison does not produce it. Only count
	// outcome constants used to populate the typed Status field.
	used := map[string]bool{}
	for _, pkg := range r.TypedPackages("internal/worker") {
		for _, file := range pkg.Syntax() {
			ast.Inspect(file, func(n ast.Node) bool {
				kv, ok := n.(*ast.KeyValueExpr)
				if !ok {
					return true
				}
				field, ok := kv.Key.(*ast.Ident)
				if !ok || field.Name != "Status" {
					return true
				}
				switch value := ast.Unparen(kv.Value).(type) {
				case *ast.SelectorExpr:
					markOutcome(pkg.Info, field, value.Sel, declared, used)
				case *ast.Ident:
					markOutcome(pkg.Info, field, value, declared, used)
				}
				return true
			})
		}
	}
	for _, name := range sortedKeys(declared) {
		if !used[name] {
			r.ReportAt(declared[name].Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "api.%s is never produced in internal/worker; emit it from a production path or remove it", name)
		}
	}
}

func markOutcome(info *types.Info, field, value *ast.Ident, declared map[string]*types.Const, used map[string]bool) {
	f, ok := info.ObjectOf(field).(*types.Var)
	c := declared[value.Name]
	if ok && f.IsField() && c != nil && info.ObjectOf(value) == c && types.Identical(f.Type(), c.Type()) {
		used[value.Name] = true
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
			r.ReportAt(declared[name].Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name}, "api.%s is never referenced in worker or session production code", name)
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
