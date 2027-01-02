package syntaxhealth

import (
	"slices"
	"strings"
	"testing"

	"github.com/odvcencio/gotreesitter"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// expectGroups states which text each node of a kind covers, outermost first.
func expectGroups(t *testing.T, language, source, kind string, want []string) {
	t.Helper()
	src := []byte(source + "\n")
	lang := resolveEntry(t.Context(), language, "", src).Language()
	tree, err := tsparse.Parse(t.Context(), lang, src, tsparse.Validation)
	testutil.FailErr(t, "parse "+language, err)
	defer tree.Release()
	root := tree.RootNode()
	var got []string
	eachNode(t.Context(), root, func(n *gotreesitter.Node) {
		if n.Type(lang) == kind {
			got = append(got, string(src[n.StartByte():n.EndByte()]))
		}
	})
	if root.HasError() || !slices.Equal(got, want) {
		t.Errorf("%s: %s in %q = %q, want %q; tree: %s", language, kind, source, got, want, root.SExpr(lang))
	}
}

// Each text begins like something else, so the parser follows several readings
// until one is left or the order decides. The reading is that of the language.
func TestAmbiguousSourceIsReadAsTheLanguageReadsIt(t *testing.T) {
	for _, test := range []struct {
		language, source, kind string
		want                   []string
	}{
		{"typescript", "f<(A) | B>(x);", "call_expression", []string{"f<(A) | B>(x)"}},
		{"typescript", "const r = a < b && c > d;", "binary_expression", []string{"a < b && c > d", "a < b", "c > d"}},
		{"tsx", "const f = (a: A, b = (c)) => a;", "arrow_function", []string{"(a: A, b = (c)) => a"}},
		{"javascript", "({a, b: [c]} = d);", "object_pattern", []string{"{a, b: [c]}"}},
		{"javascript", "const r = ({a, b: [c]});", "object", []string{"{a, b: [c]}"}},
		{"cpp", "std::map<std::string, std::vector<std::pair<int, int>>> m;", "template_argument_list", []string{"<std::string, std::vector<std::pair<int, int>>>", "<std::pair<int, int>>", "<int, int>"}},
		{"cpp", "bool r = a < b && c > d;", "binary_expression", []string{"a < b && c > d", "a < b", "c > d"}},
		{"c", "int n = (size_t)x;", "cast_expression", []string{"(size_t)x"}},
		{"c_sharp", "class A { void M() { F(G<B, C>(7)); } }", "invocation_expression", []string{"F(G<B, C>(7))", "G<B, C>(7)"}},
		{"java", "class A { Map<String, List<Integer>> m; }", "generic_type", []string{"Map<String, List<Integer>>", "List<Integer>"}},
		{"java", "class A { Object o = (String) x; }", "cast_expression", []string{"(String) x"}},
		{"kotlin", "val r = f<A>(x)", "call_expression", []string{"f<A>(x)"}},
		{"kotlin", "val r = a < b && c > d", "comparison_expression", []string{"a < b", "c > d"}},
		{"rust", "fn f() { let v = x.collect::<Vec<_>>(); }", "generic_function", []string{"x.collect::<Vec<_>>"}},
		{"python", "print(a, b)", "call", []string{"print(a, b)"}},
		{"python", "match(a, b)", "call", []string{"match(a, b)"}},
		{"php", "<?php $r = (int) $a + 1;", "cast_expression", []string{"(int) $a"}},
	} {
		t.Run(test.language+" "+strings.ReplaceAll(test.source, "/", "|"), func(t *testing.T) {
			expectGroups(t, test.language, test.source, test.kind, test.want)
		})
	}
}
