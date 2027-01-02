package structrewrite

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// langCase states one call and the capture its pattern must bind.
type langCase struct {
	lang     string
	src      string
	pattern  string
	wantBind string // expected capture of $A
	call     string // literal text of the match
}

// languageMatrix covers match counts and captures across grammar families.
var languageMatrix = []langCase{
	{
		lang:     "go",
		src:      "package main\n\nfunc main() {\n\tfmt.Println(\"x\")\n}\n",
		pattern:  `fmt.Println($A)`,
		wantBind: `"x"`, call: `fmt.Println("x")`,
	},
	{
		lang:     "python",
		src:      "print(\"x\")\n",
		pattern:  `print($A)`,
		wantBind: `"x"`, call: `print("x")`,
	},
	{
		lang:     "javascript",
		src:      "foo(1);\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "typescript",
		src:      "const x = foo(1);\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "tsx",
		src:      "const x = foo(1);\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "ruby",
		src:      "foo(1)\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "rust",
		src:      "fn m() {\n    foo(1);\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "java",
		src:      "class C {\n    void m() {\n        foo(1);\n    }\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "c",
		src:      "void f() {\n    foo(1);\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "cpp",
		src:      "void f() {\n    foo(1);\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "c_sharp",
		src:      "class C {\n    void M() {\n        Foo(1);\n    }\n}\n",
		pattern:  `Foo($A)`,
		wantBind: "1", call: "Foo(1)",
	},
	{
		lang:     "php",
		src:      "<?php\nfoo(1);\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "lua",
		src:      "foo(1)\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "bash",
		src:      "echo hi\n",
		pattern:  `echo $A`,
		wantBind: "hi", call: "echo hi",
	},
	{
		lang:     "kotlin",
		src:      "fun f() {\n    foo(1)\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "scala",
		src:      "object O {\n  def m() {\n    foo(1)\n  }\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "swift",
		src:      "func f() {\n    foo(1)\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		lang:     "elixir",
		src:      "foo(1)\n",
		pattern:  `foo($A)`,
		wantBind: "1", call: "foo(1)",
	},
	{
		// Line-oriented: the wrapper supplies the newline that terminates an
		// instruction, without which even a complete one will not parse.
		lang:     "dockerfile",
		src:      "FROM alpine\nRUN apk add curl\n",
		pattern:  `RUN $A`,
		wantBind: "apk add curl", call: "RUN apk add curl",
	},
}

func TestLanguageMatrixSearchBinds(t *testing.T) {
	testutil.SkipIfShort(t, "tree-sitter language matrix")
	for _, c := range languageMatrix {
		t.Run(c.lang, func(t *testing.T) {
			// Search: exactly one match with the expected capture.
			got := run(t, Request{LangName: c.lang, Source: []byte(c.src), Pattern: c.pattern})
			if len(got.Matches) != 1 {
				t.Fatalf("[%s] want 1 match, got %d: %+v", c.lang, len(got.Matches), got.Matches)
			}
			if bind := got.Matches[0].Bindings["A"]; bind != c.wantBind {
				t.Fatalf("[%s] capture A = %q, want %q", c.lang, bind, c.wantBind)
			}
			if text := got.Matches[0].Text; text != c.call {
				t.Fatalf("[%s] match = %q, want %q", c.lang, text, c.call)
			}
		})
	}
}

func TestLanguageMatrixCoversAllWrapperFamilies(t *testing.T) {
	// The matrix covers each grammar with a fragment wrapper.
	seen := map[string]bool{}
	for _, c := range languageMatrix {
		seen[c.lang] = true
	}
	for _, c := range languageShapeMatrix {
		seen[c.lang] = true
	}
	for lang := range patternWrappers {
		if !seen[lang] {
			t.Errorf("wrapper grammar %q is covered by neither language matrix", lang)
		}
	}
}

// TestEllipsisAcrossLanguages exercises $$$ sequence capture in several grammar
// families, proving the ellipsis matcher is language-agnostic.
func TestEllipsisAcrossLanguages(t *testing.T) {
	cases := []struct{ lang, src, pattern, want string }{
		{"go", "package main\n\nfunc main() {\n\tswap(a, b)\n}\n", `swap($$$ARGS)`, "a, b"},
		{"python", "log(1, 2, 3)\n", `log($$$ARGS)`, "1, 2, 3"},
		{"typescript", "call(a, b, c);\n", `call($$$ARGS)`, "a, b, c"},
		{"rust", "fn m() {\n    sum(1, 2, 3);\n}\n", `sum($$$ARGS)`, "1, 2, 3"},
	}
	for _, c := range cases {
		t.Run(c.lang, func(t *testing.T) {
			res := run(t, Request{LangName: c.lang, Source: []byte(c.src), Pattern: c.pattern})
			if len(res.Matches) != 1 || res.Matches[0].Bindings["ARGS"] != c.want {
				t.Fatalf("[%s] matches %+v, want ARGS %q", c.lang, res.Matches, c.want)
			}
		})
	}
}

// TestMultipleMatchesAcrossLanguages confirms every occurrence is found, not
// just the first.
func TestMultipleMatchesAcrossLanguages(t *testing.T) {
	cases := []struct {
		lang, src, pattern string
		want               []string
	}{
		{"javascript", "foo(1);\nfoo(2);\nfoo(3);\n", `foo($A)`, []string{"1", "2", "3"}},
		{"python", "print(a)\nprint(b)\n", `print($A)`, []string{"a", "b"}},
	}
	for _, c := range cases {
		t.Run(c.lang, func(t *testing.T) {
			res := run(t, Request{LangName: c.lang, Source: []byte(c.src), Pattern: c.pattern})
			var got []string
			for _, m := range res.Matches {
				got = append(got, m.Bindings["A"])
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("[%s] captures %q, want %q", c.lang, got, c.want)
			}
		})
	}
}
