//go:build !grammar_subset

package grammars

import (
	"strings"
	"testing"

	gotreesitter "github.com/odvcencio/gotreesitter"
)

func TestCairoHintRespectsQuoteKindAndEscapes(t *testing.T) {
	cases := []struct {
		name string
		src  string
	}{
		{"double_with_single", "func f() {\n    %{ x = \"it's %} fine\" %}\n    return ()\n}\n"},
		{"single_with_double", "func f() {\n    %{ x = 'say \"%} hi\"' %}\n    return ()\n}\n"},
		{"escaped_double", "func f() {\n    %{ x = \"a \\\" %} b\" %}\n    return ()\n}\n"},
		{"triple_double", "func f() {\n    %{ x = \"\"\"a \" %} b\"\"\" %}\n    return ()\n}\n"},
		{"triple_single", "func f() {\n    %{ x = '''a ' %} b''' %}\n    return ()\n}\n"},
	}
	lang := CairoLanguage()
	parser := gotreesitter.NewParser(lang)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := parser.Parse([]byte(tc.src))
			if err != nil {
				t.Fatalf("Parse error = %v", err)
			}
			if tree == nil || tree.RootNode() == nil || tree.RootNode().HasError() {
				t.Fatalf("unexpected parse error for %s:\n%s", tc.name, tree.RootNode().SExpr(lang))
			}
		})
	}
}

func TestCMakeBracketedContentEndsAtRealClose(t *testing.T) {
	src := []byte("message([=[x]]=])\nset(AFTER 1)\n")
	lang := CmakeLanguage()
	tree, err := gotreesitter.NewParser(lang).Parse(src)
	if err != nil {
		t.Fatalf("Parse error = %v", err)
	}
	root := tree.RootNode()
	if root == nil || root.HasError() {
		t.Fatalf("unexpected parse error:\n%s", root.SExpr(lang))
	}
	if root.ChildCount() < 2 {
		t.Fatalf("expected 2 top-level commands, got %d:\n%s", root.ChildCount(), root.SExpr(lang))
	}
}

func TestKconfigHelpTextEndsAfterBlankIndentedLine(t *testing.T) {
	src := []byte("config FOO\n" +
		"    bool \"Foo\"\n" +
		"    help\n" +
		"    First help line.\n" +
		"    \n" +
		"config BAR\n" +
		"    bool \"Bar\"\n")
	lang := KconfigLanguage()
	tree, err := gotreesitter.NewParser(lang).Parse(src)
	if err != nil {
		t.Fatalf("Parse error = %v", err)
	}
	root := tree.RootNode()
	if root == nil || root.HasError() {
		t.Fatalf("unexpected parse error:\n%s", root.SExpr(lang))
	}
	help := firstKconfigNodeByType(root, lang, "help_text")
	if help == nil {
		t.Fatalf("missing help_text:\n%s", root.SExpr(lang))
	}
	if strings.Contains(help.Text(src), "config BAR") {
		t.Fatalf("help_text consumed dedented sibling: %q", help.Text(src))
	}
}

func TestNushellRawStringDoesNotEndOnInnerHash(t *testing.T) {
	src := []byte("let s = r#'ab#cd'#\nlet n = 1\n")
	lang := NushellLanguage()
	tree, err := gotreesitter.NewParser(lang).Parse(src)
	if err != nil {
		t.Fatalf("Parse error = %v", err)
	}
	root := tree.RootNode()
	if root == nil || root.HasError() {
		t.Fatalf("unexpected parse error:\n%s", root.SExpr(lang))
	}
	if root.ChildCount() < 2 {
		t.Fatalf("expected 2 statements, got %d:\n%s", root.ChildCount(), root.SExpr(lang))
	}
}

func TestCppRawStringDelimiter16Allowed17Rejected(t *testing.T) {
	lang := CppLanguage()
	parser := gotreesitter.NewParser(lang)
	for _, tc := range []struct {
		name    string
		delim   string
		wantErr bool
	}{
		{"len15", strings.Repeat("a", 15), false},
		{"len16", strings.Repeat("a", 16), false},
		{"len17", strings.Repeat("a", 17), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := []byte("const char* s = R\"" + tc.delim + "(hello)" + tc.delim + "\";\n")
			tree, err := parser.Parse(src)
			if err != nil {
				t.Fatalf("Parse error = %v", err)
			}
			gotErr := tree == nil || tree.RootNode() == nil || tree.RootNode().HasError()
			if gotErr != tc.wantErr {
				t.Fatalf("HasError = %v, want %v:\n%s", gotErr, tc.wantErr, tree.RootNode().SExpr(lang))
			}
		})
	}
}

func TestRubyHeredocUnicodeDelimiterTerminates(t *testing.T) {
	src := []byte("x = <<~ÉND\n  hello\nÉND\ny = 1\n")
	lang := RubyLanguage()
	tree, err := gotreesitter.NewParser(lang).Parse(src)
	if err != nil {
		t.Fatalf("Parse error = %v", err)
	}
	root := tree.RootNode()
	if root == nil || root.HasError() {
		t.Fatalf("unexpected parse error:\n%s", root.SExpr(lang))
	}
	if root.ChildCount() < 2 {
		t.Fatalf("expected 2 statements after unicode heredoc, got %d:\n%s", root.ChildCount(), root.SExpr(lang))
	}
}

func TestScalaKeywordPrefixBeforeIdentifierPreservesAutoSemicolon(t *testing.T) {
	src := []byte("object M {\n  def f(c: Boolean) = {\n    if (c) 1\n    else_value\n  }\n}\n")
	lang := ScalaLanguage()
	tree, err := gotreesitter.NewParser(lang).Parse(src)
	if err != nil {
		t.Fatalf("Parse error = %v", err)
	}
	root := tree.RootNode()
	if root == nil || root.HasError() {
		t.Fatalf("unexpected parse error:\n%s", root.SExpr(lang))
	}
	// Without the semicolon both lines join into "1 else_value".
	var parent string
	var walk func(*gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		for i := 0; i < n.ChildCount(); i++ {
			child := n.Child(i)
			if child.ChildCount() == 0 && child.Text(src) == "else_value" {
				parent = n.Type(lang)
			}
			walk(child)
		}
	}
	walk(root)
	if parent != "block" {
		t.Fatalf("else_value belongs to %q, want its own statement in the block:\n%s", parent, root.SExpr(lang))
	}
}

func TestScssSelectorLookaheadIgnoresCommentsAndQuotedBraces(t *testing.T) {
	lang := ScssLanguage()
	parser := gotreesitter.NewParser(lang)
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"comment_semicolon_in_selector", "a:hover/*;*/ { color: red; }\n"},
		{"quoted_brace_in_property", "a { content: \"{\"; color: red; }\n"},
		{"url_in_property", "a { background: url(https://x.test/a.png); }\nb { color: red; }\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := parser.Parse([]byte(tc.src))
			if err != nil {
				t.Fatalf("Parse error = %v", err)
			}
			root := tree.RootNode()
			if root == nil || root.HasError() {
				t.Fatalf("unexpected parse error for %s:\n%s", tc.name, root.SExpr(lang))
			}
			isSelector := strings.Contains(root.SExpr(lang), "pseudo_class_selector")
			if wantSelector := strings.Contains(tc.src, ":hover"); isSelector != wantSelector {
				t.Fatalf("read as a pseudo-class selector = %v, want %v:\n%s", isSelector, wantSelector, root.SExpr(lang))
			}
		})
	}
}

func TestXmlDifferentUnicodeTagNamesDoNotMatch(t *testing.T) {
	// 'A' (0x41) and 'Ł' (0x141) share the same low byte 0x41.
	src := []byte("<A></\u0141>")
	lang := XmlLanguage()
	tree, err := gotreesitter.NewParser(lang).Parse(src)
	if err != nil {
		t.Fatalf("Parse error = %v", err)
	}
	root := tree.RootNode()
	if root == nil || !root.HasError() {
		t.Fatalf("expected mismatched tag error for <A></Ł>, got:\n%s", root.SExpr(lang))
	}
}

func TestYamlQuotedStringEndsAfterLeadingDashOrDot(t *testing.T) {
	lang := YamlLanguage()
	parser := gotreesitter.NewParser(lang)
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"double_dash", "a: \"x\n-\"\nb: 1\n"},
		{"double_dot", "a: \"x\n.\"\nb: 1\n"},
		{"single_dash", "a: 'x\n-'\nb: 1\n"},
		{"single_dot", "a: 'x\n.'\nb: 1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := parser.Parse([]byte(tc.src))
			if err != nil {
				t.Fatalf("Parse error = %v", err)
			}
			root := tree.RootNode()
			if root == nil || root.HasError() {
				t.Fatalf("unexpected parse error for %s:\n%s", tc.name, root.SExpr(lang))
			}
		})
	}
}
