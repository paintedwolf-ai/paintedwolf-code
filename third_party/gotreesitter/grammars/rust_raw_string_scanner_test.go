//go:build !grammar_subset || grammar_subset_rust

package grammars

import (
	"testing"

	gotreesitter "github.com/odvcencio/gotreesitter"
)

func TestRustRawStringPreservesLeadingWhitespace(t *testing.T) {
	lang := RustLanguage()
	parser := gotreesitter.NewParser(lang)

	cases := []struct {
		name        string
		src         string
		wantContent string
	}{
		{name: "leading_space", src: "const S: &str = r#\" x\"#;\n", wantContent: " x"},
		{name: "whitespace_only", src: "const S: &str = r#\"   \"#;\n", wantContent: "   "},
		{name: "leading_newline_and_tab", src: "const S: &str = r#\"\n\tx\"#;\n", wantContent: "\n\tx"},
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
				t.Fatalf("Parse(%q) has syntax error: %s", tc.src, root.SExpr(lang))
			}
			var found string
			var walk func(*gotreesitter.Node)
			walk = func(n *gotreesitter.Node) {
				if n == nil || found != "" {
					return
				}
				if n.Type(lang) == "string_content" {
					found = n.Text([]byte(tc.src))
					return
				}
				for i := 0; i < n.ChildCount(); i++ {
					walk(n.Child(i))
				}
			}
			walk(root)
			if found != tc.wantContent {
				t.Fatalf("string_content = %q, want %q", found, tc.wantContent)
			}
		})
	}
}
