//go:build !grammar_subset || grammar_subset_r

package grammars

import (
	"testing"

	gotreesitter "github.com/odvcencio/gotreesitter"
)

func TestRElseIdentifierPrefixRetainsFullSpelling(t *testing.T) {
	lang := RLanguage()
	parser := gotreesitter.NewParser(lang)

	t.Run("elsewhere_after_if_in_braces", func(t *testing.T) {
		src := "{\n  if (ok) x\n  elsewhere <- 1\n}\n"
		tree, err := parser.Parse([]byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		defer tree.Release()
		root := tree.RootNode()
		if root.HasError() {
			t.Fatalf("Parse had syntax error: %s", root.SExpr(lang))
		}
		foundIdent := false
		var walk func(*gotreesitter.Node)
		walk = func(n *gotreesitter.Node) {
			if n == nil {
				return
			}
			if n.Type(lang) == "identifier" && n.Text([]byte(src)) == "elsewhere" {
				foundIdent = true
			}
			for i := 0; i < n.ChildCount(); i++ {
				walk(n.Child(i))
			}
		}
		walk(root)
		if !foundIdent {
			t.Fatalf("identifier %q was split or lost: %s", "elsewhere", root.SExpr(lang))
		}
	})

	t.Run("genuine_else_still_binds", func(t *testing.T) {
		src := "{\n  if (ok) x\n  else y\n}\n"
		tree, err := parser.Parse([]byte(src))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		defer tree.Release()
		if tree.RootNode().HasError() {
			t.Fatalf("genuine else failed to parse: %s", tree.RootNode().SExpr(lang))
		}
	})
}
