package messageclassifier

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

func typeCheckPayloadSnippet(t *testing.T, exprSrc string) (*invariants.TypedPackage, *ast.BinaryExpr) {
	t.Helper()
	fset := token.NewFileSet()

	apiSrc := `package api
type Message struct {
	Kind string
	CompletionReport *int
	ToolCalls []int
}
`
	apiFile, err := parser.ParseFile(fset, "api.go", apiSrc, 0)
	if err != nil {
		t.Fatalf("parse synthetic api package: %v", err)
	}
	apiPkg, err := (&types.Config{}).Check(apiPkgPath, fset, []*ast.File{apiFile}, nil)
	if err != nil {
		t.Fatalf("typecheck synthetic api package: %v", err)
	}

	src := "package sample\nimport \"github.com/lycaon/lycaon/pkg/api\"\nfunc check(msg *api.Message) any { return " + exprSrc + " }\n"
	file, err := parser.ParseFile(fset, "sample.go", src, 0)
	if err != nil {
		t.Fatalf("parse snippet %q: %v", exprSrc, err)
	}
	info := &types.Info{
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
		Types:      map[ast.Expr]types.TypeAndValue{},
	}
	cfg := types.Config{
		Importer: syntheticImporter{apiPkgPath: apiPkg},
	}
	pkg, err := cfg.Check("sample", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("typecheck snippet %q: %v", exprSrc, err)
	}

	var bin *ast.BinaryExpr
	ast.Inspect(file, func(n ast.Node) bool {
		if b, ok := n.(*ast.BinaryExpr); ok && bin == nil {
			bin = b
			return false
		}
		return true
	})
	if bin == nil {
		t.Fatalf("no binary expression found in %q", exprSrc)
	}
	return &invariants.TypedPackage{Types: pkg, Info: info}, bin
}

type syntheticImporter map[string]*types.Package

func (m syntheticImporter) Import(path string) (*types.Package, error) {
	return m[path], nil
}

func TestPayloadNilOrLenTest(t *testing.T) {
	payloadFields := map[string]bool{
		"CompletionReport": true,
		"ToolCalls":        true,
	}

	cases := []struct {
		name string
		expr string
		want string
	}{
		// Nil checks in both operand orders.
		{name: "nil_eql_rhs", expr: "msg.CompletionReport == nil", want: "CompletionReport"},
		{name: "nil_eql_lhs", expr: "nil == msg.CompletionReport", want: "CompletionReport"},
		{name: "nil_neq_rhs", expr: "msg.CompletionReport != nil", want: "CompletionReport"},
		{name: "nil_neq_lhs", expr: "nil != msg.CompletionReport", want: "CompletionReport"},

		// Length/zero checks in both operand orders across equality and ordering operators.
		{name: "len_eql_rhs", expr: "len(msg.ToolCalls) == 0", want: "ToolCalls"},
		{name: "len_eql_lhs", expr: "0 == len(msg.ToolCalls)", want: "ToolCalls"},
		{name: "len_neq_rhs", expr: "len(msg.ToolCalls) != 0", want: "ToolCalls"},
		{name: "len_neq_lhs", expr: "0 != len(msg.ToolCalls)", want: "ToolCalls"},
		{name: "len_gtr_rhs", expr: "len(msg.ToolCalls) > 0", want: "ToolCalls"},
		{name: "len_lss_lhs", expr: "0 < len(msg.ToolCalls)", want: "ToolCalls"},
		{name: "len_geq_rhs", expr: "len(msg.ToolCalls) >= 0", want: "ToolCalls"},
		{name: "len_leq_lhs", expr: "0 <= len(msg.ToolCalls)", want: "ToolCalls"},
		{name: "len_lss_rhs", expr: "len(msg.ToolCalls) < 0", want: "ToolCalls"},
		{name: "len_gtr_lhs", expr: "0 > len(msg.ToolCalls)", want: "ToolCalls"},
		{name: "len_leq_rhs", expr: "len(msg.ToolCalls) <= 0", want: "ToolCalls"},
		{name: "len_geq_lhs", expr: "0 >= len(msg.ToolCalls)", want: "ToolCalls"},

		// Unrelated operator negatives.
		{name: "add_zero_rhs", expr: "len(msg.ToolCalls) + 0", want: ""},
		{name: "add_zero_lhs", expr: "0 + len(msg.ToolCalls)", want: ""},
		{name: "sub_zero_rhs", expr: "len(msg.ToolCalls) - 0", want: ""},
		{name: "mul_zero_rhs", expr: "len(msg.ToolCalls) * 0", want: ""},
		{name: "or_zero_rhs", expr: "len(msg.ToolCalls) | 0", want: ""},
		{name: "len_nonzero_rhs", expr: "len(msg.ToolCalls) > 1", want: ""},
		{name: "len_nonzero_lhs", expr: "1 < len(msg.ToolCalls)", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg, bin := typeCheckPayloadSnippet(t, tc.expr)
			if got := payloadNilOrLenTest(pkg, bin, payloadFields, nil); got != tc.want {
				t.Fatalf("payloadNilOrLenTest(%q) = %q, want %q", tc.expr, got, tc.want)
			}
		})
	}

	t.Run("ordering_op_does_not_match_nil", func(t *testing.T) {
		pkg, bin := typeCheckPayloadSnippet(t, "msg.CompletionReport == nil")
		ordering := &ast.BinaryExpr{X: bin.X, Op: token.LSS, Y: bin.Y}
		if got := payloadNilOrLenTest(pkg, ordering, payloadFields, nil); got != "" {
			t.Fatalf("payloadNilOrLenTest(ordering nil) = %q, want empty", got)
		}
	})
}
