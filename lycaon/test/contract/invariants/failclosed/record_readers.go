package failclosed

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

const coordinationRecordsDir = "internal/coordinationrecords"

// recordReadersCanReportGaps enforces that every record relation reader wired
// in internal/coordinationrecords returns ([]Row, []recordrelations.Incomplete, error)
// directly rather than wrapping a gapless reader with recordrelations.CompleteReader.
func recordReadersCanReportGaps(r *invariants.Run) {
	relPkg := r.TypedPackage("internal/recordrelations")
	completeObj := relPkg.Types.Scope().Lookup("CompleteReader")
	completeFn, ok := completeObj.(*types.Func)
	if !ok {
		r.Fatalf("internal/recordrelations.CompleteReader is not a function")
	}

	coordPkg := r.TypedPackage(coordinationRecordsDir)
	checked := 0
	for i, file := range coordPkg.Syntax() {
		if ast.IsGenerated(file) {
			continue
		}
		rel := coordPkg.Files[i].Rel
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			checked++
			if typeutil.Callee(coordPkg.Info, call) == completeFn {
				r.ReportAt(call.Pos(), rel+":CompleteReader", "coordinationrecords reader must return ([]Row, []recordrelations.Incomplete, error) directly instead of wrapping with CompleteReader")
			}
			return true
		})
	}
	r.Expect(checked, "call expressions inspected in internal/coordinationrecords")
}
