package failclosed

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/types/typeutil"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const sourceSnapshotDir = "internal/sourcesnapshot"

// sourceComparisonsAskWhatWasLeftOut requires every function that walks the
// difference of two source generations to ask whether a path was looked for. It
// does not see what the function does with the answer, or a deletion inferred
// without Store.Diff.
func sourceComparisonsAskWhatWasLeftOut(r *invariants.Run) {
	snapshots := r.TypedPackage(sourceSnapshotDir).Types
	method := func(typeName, name string) types.Object {
		named, ok := snapshots.Scope().Lookup(typeName).(*types.TypeName)
		if !ok {
			r.Fatalf("%s.%s is not a type", sourceSnapshotDir, typeName)
		}
		found, _, _ := types.LookupFieldOrMethod(named.Type(), true, snapshots, name)
		if _, ok := found.(*types.Func); !ok {
			r.Fatalf("%s.%s has no method %s", sourceSnapshotDir, typeName, name)
		}
		return found
	}
	diff := method("Store", "Diff")
	asks := map[types.Object]bool{method("Comparison", "Observed"): true, method("Gaps", "Unread"): true}

	compared := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for i, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				var walks []*ast.CallExpr
				asked := false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if call, ok := n.(*ast.CallExpr); ok {
						callee := typeutil.Callee(pkg.Info, call)
						if callee == diff {
							walks = append(walks, call)
						}
						asked = asked || callee != nil && asks[callee]
					}
					return true
				})
				compared += len(walks)
				if asked {
					continue
				}
				for _, call := range walks {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: pkg.Files[i].Rel + ":" + fn.Name.Name},
						"%s takes every path missing from a source generation for deleted; ask Comparison.Observed or Gaps.Unread whether it was looked for", fn.Name.Name)
				}
			}
		}
	}
	r.Expect(compared, "comparisons of two source generations")
}
