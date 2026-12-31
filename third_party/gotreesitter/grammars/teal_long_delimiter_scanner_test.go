//go:build !grammar_subset || grammar_subset_teal

package grammars

import (
	"testing"

	gotreesitter "github.com/odvcencio/gotreesitter"
)

func TestTealClosingDelimitersSurviveOverlappingBrackets(t *testing.T) {
	lang := TealLanguage()
	parser := gotreesitter.NewParser(lang)

	cases := []struct {
		name string
		src  string
	}{
		{name: "long_string_overlapping_bracket", src: "local s: string = [=[x]]=]\nlocal after: number = 1\n"},
		{name: "long_comment_overlapping_bracket", src: "--[=[x]]=]\nlocal after: number = 1\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := parser.Parse([]byte(tc.src))
			if err != nil {
				t.Fatalf("Parse(%q): %v", tc.src, err)
			}
			defer tree.Release()
			root := tree.RootNode()
			if root.HasError() {
				t.Fatalf("Parse(%q) had syntax error: %s", tc.src, root.SExpr(lang))
			}
			foundAfter := false
			var walk func(*gotreesitter.Node)
			walk = func(n *gotreesitter.Node) {
				if n == nil {
					return
				}
				if n.Type(lang) == "identifier" && n.Text([]byte(tc.src)) == "after" {
					foundAfter = true
				}
				for i := 0; i < n.ChildCount(); i++ {
					walk(n.Child(i))
				}
			}
			walk(root)
			if !foundAfter {
				t.Fatalf("following statement identifier %q was swallowed: %s", "after", root.SExpr(lang))
			}
		})
	}
}
