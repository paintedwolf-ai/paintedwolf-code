package syntaxhealth

import (
	"context"
	"github.com/odvcencio/gotreesitter"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
)

func TestCapturedSwiftSource(t *testing.T) {
	for _, name := range []string{"level.swift", "user-prompt.swift"} {
		t.Run(name, func(t *testing.T) {
			src, err := os.ReadFile("testdata/swift/" + name)
			testutil.FailErr(t, "read captured Swift source", err)
			start := time.Now()
			report := Analyze(context.Background(), "swift", name, src, tsparse.Validation)
			t.Logf("bytes=%d elapsed=%s report=%+v", len(src), time.Since(start), report)
			if report.Status != StatusClean {
				t.Fatalf("captured Swift source did not parse cleanly: %+v", report)
			}
		})
	}
}

func TestSwiftConditionRecoveryPreservesSourceErrors(t *testing.T) {
	for _, header := range []string{"if !items.isEmpty", "if let item = maybeItem", "while !items.isEmpty", "while let item = nextItem()"} {
		t.Run(header, func(t *testing.T) {
			src := []byte("func run() {\n" + header + " {\nlet value =\n}\n}\n")
			report := Analyze(context.Background(), "swift", "broken.swift", src, tsparse.Validation)
			if report.Status != StatusBroken || len(report.Diagnostics) == 0 {
				t.Fatalf("control-flow recovery hid an incomplete initializer: %+v", report)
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
