package syntaxhealth

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/odvcencio/gotreesitter"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
)

func TestSwiftSource(t *testing.T) {
	for _, name := range []string{"level.swift", "user-prompt.swift", "control-flow.swift", "declarations.swift"} {
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile("testdata/swift/" + name)
			testutil.FailErr(t, "read Swift source", err)
			start := time.Now()
			report := Analyze(context.Background(), "swift", name, src, tsparse.Validation)
			t.Logf("bytes=%d elapsed=%s report=%+v", len(src), time.Since(start), report)
			if report.Status != StatusClean {
				t.Fatalf("Swift source did not parse cleanly: %+v", report)
			}
		})
	}
}

func TestSwiftBrokenInitializerIsReportedInItsHeader(t *testing.T) {
	for _, header := range []string{"if !items.isEmpty", "if let item = maybeItem", "while !items.isEmpty", "while let item = nextItem()"} {
		t.Run(header, func(t *testing.T) {
			src := []byte("func run() {\n" + header + " {\nlet value =\n}\n}\n")
			report := Analyze(context.Background(), "swift", "broken.swift", src, tsparse.Validation)
			if report.Status != StatusBroken || len(report.Diagnostics) == 0 {
				t.Fatalf("an incomplete initializer was not reported: %+v", report)
			}
		})
	}
}

func TestSwiftMixedConditionPreservesNestedStatements(t *testing.T) {
	const first = "if h.ok { use(h) }"
	const second = "if let v = h.value { use(v) }"
	const outer = "if flag, let h = hint { " + first + "; " + second + " }"
	src := []byte("func f() {\n" + outer + "\n}\n")
	lang := resolveEntry(t.Context(), "swift", "mixed.swift", src).Language()
	tree, err := tsparse.Parse(t.Context(), lang, src, tsparse.Validation)
	testutil.FailErr(t, "parse mixed Swift condition", err)
	defer tree.Release()
	root := tree.RootNode()
	if root.HasError() {
		t.Fatal(root.SExpr(lang))
	}
	var spans []string
	var visit func(*gotreesitter.Node)
	visit = func(n *gotreesitter.Node) {
		if n.Type(lang) == "if_statement" {
			spans = append(spans, string(src[n.StartByte():n.EndByte()]))
		}
		for i := 0; i < n.ChildCount(); i++ {
			visit(n.Child(i))
		}
	}
	visit(root)
	if !slices.Equal(spans, []string{outer, first, second}) {
		t.Fatalf("if statement spans = %q", spans)
	}
}

// TestSwiftExpressionGrouping states which text each expression covers, outermost
// first. The groups follow Swift's own operator precedence.
func TestSwiftExpressionGrouping(t *testing.T) {
	for _, test := range []struct {
		source, kind string
		want         []string
	}{
		{"let r = a == b.c", "navigation_expression", []string{"b.c"}},
		{"let r = a < b && c > d", "comparison_expression", []string{"a < b", "c > d"}},
		{"let r = 1 + f(x)", "call_expression", []string{"f(x)"}},
		{"let r = f(x) { y }", "call_expression", []string{"f(x) { y }"}},
		{"let r = try f(x) + 1", "try_expression", []string{"try f(x) + 1"}},
		{"let r = a >> (b - 1) + c<<2", "bitwise_operation", []string{"a >> (b - 1)", "c<<2"}},
		{"let r = a | b & c << 1", "bitwise_operation", []string{"a | b & c << 1", "b & c << 1", "c << 1"}},
		{"let r = a & b + -c << d.e", "bitwise_operation", []string{"a & b", "-c << d.e"}},
		{"let prefix = open\nlet r = prefix.a(copy)", "call_expression", []string{"prefix.a(copy)"}},
		{"for i in 0..<n { f(i) }", "call_expression", []string{"f(i)"}},
		{"struct A { }\n/* b */\nstruct C { }", "class_declaration", []string{"struct A { }", "struct C { }"}},
		{"var a: B<C<Int>>?\nvar d: Int??", "optional_type", []string{"B<C<Int>>?", "Int??"}},
		{"let r = a ?? b?[0]", "call_expression", []string{"b?[0]"}},
		{"let r = a + b?.c", "navigation_expression", []string{"b?.c"}},
		{"let r = Int??.self", "navigation_expression", []string{"Int??.self"}},
		{"let r = f() { didSetFlag = true }", "lambda_literal", []string{"{ didSetFlag = true }"}},
		{"var r = f() { /* a */ @B(c) didSet { } }", "willset_didset_block", []string{"{ /* a */ @B(c) didSet { } }"}},
		{"repeat { } while a && b { c }", "call_expression", []string{"b { c }"}},
		{"let r = unsafe (a) + unsafe -b", "unsafe_expression", []string{"unsafe (a) + unsafe -b", "unsafe -b"}},
		{"let r = unsafe(a) + copy (b)", "call_expression", []string{"unsafe(a)", "copy (b)"}},
		{"let r = unsafe ≥ b", "infix_expression", []string{"unsafe ≥ b"}},
		{"let r = unsafe ..< b", "range_expression", []string{"unsafe ..< b"}},
		{"let r = unsafe .b", "unsafe_expression", []string{"unsafe .b"}},
	} {
		t.Run(strings.ReplaceAll(test.source, "/", "|"), func(t *testing.T) {
			src := []byte(test.source + "\n")
			lang := resolveEntry(t.Context(), "swift", "group.swift", src).Language()
			tree, err := tsparse.Parse(t.Context(), lang, src, tsparse.Validation)
			testutil.FailErr(t, "parse Swift expression", err)
			defer tree.Release()
			root := tree.RootNode()
			var got []string
			eachNode(t.Context(), root, func(n *gotreesitter.Node) {
				if n.Type(lang) == test.kind {
					got = append(got, string(src[n.StartByte():n.EndByte()]))
				}
			})
			if root.HasError() || !slices.Equal(got, test.want) {
				t.Fatalf("%s = %q, want %q; tree: %s", test.kind, got, test.want, root.SExpr(lang))
			}
		})
	}
}
