//go:build !grammar_subset || grammar_subset_svelte

package grammars

import (
	"strings"
	"testing"

	gotreesitter "github.com/odvcencio/gotreesitter"
)

func TestSvelteEachRawTextRespectsWordAndBracketBoundaries(t *testing.T) {
	lang := SvelteLanguage()
	parser := gotreesitter.NewParser(lang)

	cases := []struct {
		name     string
		src      string
		wantExpr string
		wantName string
	}{
		{name: "word_ending_in_as", src: "{#each ideas as idea}<p>{idea}</p>{/each}\n", wantExpr: "ideas", wantName: "idea"},
		{name: "plain_items", src: "{#each items as item}<p>{item}</p>{/each}\n", wantExpr: "items", wantName: "item"},
		{name: "type_cast_in_parens", src: "{#each (x as T[]) as item}<p>{item}</p>{/each}\n", wantExpr: "(x as T[])", wantName: "item"},
		{name: "string_containing_as", src: "{#each (\" as \") as item}<p>{item}</p>{/each}\n", wantExpr: "(\" as \")", wantName: "item"},
		{name: "regex_with_open_paren", src: "{#each s.split(/\\(/) as part}<p>{part}</p>{/each}\n", wantExpr: "s.split(/\\(/)", wantName: "part"},
		{name: "regex_with_class", src: "{#each s.split(/[(/]/) as part}<p>{part}</p>{/each}\n", wantExpr: "s.split(/[(/]/)", wantName: "part"},
		{name: "division", src: "{#each rows(n / 2, (m) / 2) as row}<p>{row}</p>{/each}\n", wantExpr: "rows(n / 2, (m) / 2)", wantName: "row"},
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
			var rawTexts []string
			var walk func(*gotreesitter.Node)
			walk = func(n *gotreesitter.Node) {
				if n == nil {
					return
				}
				if n.Type(lang) == "each_start" {
					for i := 0; i < n.ChildCount(); i++ {
						child := n.Child(i)
						if child.Type(lang) == "svelte_raw_text" {
							rawTexts = append(rawTexts, strings.TrimSpace(child.Text([]byte(tc.src))))
						}
					}
					return
				}
				for i := 0; i < n.ChildCount(); i++ {
					walk(n.Child(i))
				}
			}
			walk(root)
			if len(rawTexts) != 2 || rawTexts[0] != tc.wantExpr || rawTexts[1] != tc.wantName {
				t.Fatalf("each_start raw texts = %q, want [%q %q] (tree=%s)", rawTexts, tc.wantExpr, tc.wantName, root.SExpr(lang))
			}
		})
	}
}
