package guidancescan

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestFormatCallHintCodeExtractsCoordinatorNudgeThirdArg(t *testing.T) {
	src := `package sample
func f() {
	_, _ = guidance.FormatCoordinatorNudge(ctx, rejectFmt, "UNKNOWN_NUDGE_CODE", nil)
	_, _ = rejectFmt.Format("UNKNOWN_FORMAT_CODE", nil)
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", src, 0)
	if err != nil {
		t.Fatalf("parse sample: %v", err)
	}
	got := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if code, ok := formatCallHintCode(call); ok {
			got[code] = true
		}
		return true
	})
	if !got["UNKNOWN_NUDGE_CODE"] {
		t.Fatalf("formatCallHintCode missed FormatCoordinatorNudge 3rd argument; got %v", got)
	}
	if !got["UNKNOWN_FORMAT_CODE"] {
		t.Fatalf("formatCallHintCode missed rejectFmt.Format 1st argument; got %v", got)
	}
}
