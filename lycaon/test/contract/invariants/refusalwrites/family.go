// Package refusalwrites holds the contract that a refusal is changed only by
// the function that made it or as a copy.
package refusalwrites

import (
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const refusalPackage = "internal/toolrejection"

// Family is the rule table for writes into refusals.
var Family = invariants.Family{Name: "refusalwrites", Invariants: []invariants.Invariant{{
	Name:    "refusals-are-changed-only-as-copies",
	Claim:   "A function writes facts only into a refusal it made or cloned, because whoever raised or keeps the other one still reads it.",
	Anchors: []invariants.Anchor{invariants.Decl(refusalPackage, "ToolReject"), invariants.Func(refusalPackage, "Amend")},
	Check: func(r *invariants.Run) {
		rejectPkg := r.TypedPackage(refusalPackage).Types
		reject := rejectPkg.Scope().Lookup("ToolReject").Type().(*types.Named)
		modulePrefix := strings.TrimSuffix(rejectPkg.Path(), refusalPackage)
		prog, built := invariants.BuildSSA(r.Types(), needsSSAFor(r.Types(), rejectPkg))
		for _, write := range ScanPackages(prog, built, reject, modulePrefix) {
			r.ReportAt(write.Pos, invariants.ID{Call: "check", Finding: "violation", Key: write.Func}, "%s changes a refusal %s", write.Func, write.Origin)
		}
	},
}}}

// NeedsSSA returns the package predicate for the refusal-writes SSA program.
func NeedsSSA(typed *invariants.Program) func(*invariants.TypedPackage) bool {
	var rejectPkg *types.Package
	for path, pkg := range typed.Packages {
		if pkg != nil && pkg.Types != nil && (path == refusalPackage || strings.HasSuffix(path, "/"+refusalPackage)) {
			rejectPkg = pkg.Types
			break
		}
	}
	if rejectPkg == nil {
		return func(*invariants.TypedPackage) bool { return false }
	}
	return needsSSAFor(typed, rejectPkg)
}

func needsSSAFor(typed *invariants.Program, rejectPkg *types.Package) func(*invariants.TypedPackage) bool {
	modulePrefix := strings.TrimSuffix(rejectPkg.Path(), refusalPackage)
	reaches := map[*types.Package]bool{rejectPkg: true}
	var importsRefusal func(*types.Package) bool
	importsRefusal = func(tp *types.Package) bool {
		if seen, ok := reaches[tp]; ok {
			return seen
		}
		reaches[tp] = false
		for _, imp := range tp.Imports() {
			if importsRefusal(imp) {
				reaches[tp] = true
				return true
			}
		}
		return false
	}
	needed := map[*types.Package]bool{}
	var markDeps func(*types.Package)
	markDeps = func(tp *types.Package) {
		for _, imp := range tp.Imports() {
			if !strings.HasPrefix(imp.Path(), modulePrefix) || needed[imp] {
				continue
			}
			needed[imp] = true
			markDeps(imp)
		}
	}
	for _, pkg := range typed.Packages {
		if pkg != nil && pkg.Types != nil && pkg.Info != nil && importsRefusal(pkg.Types) {
			needed[pkg.Types] = true
			markDeps(pkg.Types)
		}
	}
	return func(pkg *invariants.TypedPackage) bool {
		if pkg == nil || pkg.Types == nil || pkg.Info == nil {
			return false
		}
		if importsRefusal(pkg.Types) {
			return true
		}
		return needed[pkg.Types] && hasContainerParam(pkg.Types)
	}
}

func hasContainerParam(tp *types.Package) bool {
	scope := tp.Scope()
	for _, name := range scope.Names() {
		switch obj := scope.Lookup(name).(type) {
		case *types.Func:
			if sigTakesContainer(obj.Type().(*types.Signature)) {
				return true
			}
		case *types.TypeName:
			if named, ok := obj.Type().(*types.Named); ok {
				for i := range named.NumMethods() {
					if sigTakesContainer(named.Method(i).Type().(*types.Signature)) {
						return true
					}
				}
			}
		}
	}
	return false
}

func sigTakesContainer(sig *types.Signature) bool {
	params := sig.Params()
	for i := range params.Len() {
		if isContainer(params.At(i).Type()) {
			return true
		}
	}
	return false
}
