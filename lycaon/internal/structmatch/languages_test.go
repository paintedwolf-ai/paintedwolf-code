package structmatch

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// langCase is one source with a single match in one grammar.
type langCase struct {
	lang     string
	src      string
	pattern  string
	wantBind string // expected capture of $A
}

// languageMatrix covers match counts and captures across grammar families.
var languageMatrix = []langCase{
	{
		lang:     "go",
		src:      "package main\n\nfunc main() {\n\tfmt.Println(\"x\")\n}\n",
		pattern:  `fmt.Println($A)`,
		wantBind: `"x"`,
	},
	{
		lang:     "python",
		src:      "print(\"x\")\n",
		pattern:  `print($A)`,
		wantBind: `"x"`,
	},
	{
		lang:     "javascript",
		src:      "foo(1);\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "typescript",
		src:      "const x = foo(1);\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "tsx",
		src:      "const x = foo(1);\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "ruby",
		src:      "foo(1)\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "rust",
		src:      "fn m() {\n    foo(1);\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "java",
		src:      "class C {\n    void m() {\n        foo(1);\n    }\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "c",
		src:      "void f() {\n    foo(1);\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "cpp",
		src:      "void f() {\n    foo(1);\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "c_sharp",
		src:      "class C {\n    void M() {\n        Foo(1);\n    }\n}\n",
		pattern:  `Foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "php",
		src:      "<?php\nfoo(1);\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "lua",
		src:      "foo(1)\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "bash",
		src:      "echo hi\n",
		pattern:  `echo $A`,
		wantBind: "hi",
	},
	{
		lang:     "kotlin",
		src:      "fun f() {\n    foo(1)\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "scala",
		src:      "object O {\n  def m() {\n    foo(1)\n  }\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "swift",
		src:      "func f() {\n    foo(1)\n}\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		lang:     "elixir",
		src:      "foo(1)\n",
		pattern:  `foo($A)`,
		wantBind: "1",
	},
	{
		// Line-oriented: the wrapper supplies the newline that terminates an
		// instruction, without which even a complete one will not parse.
		lang:     "dockerfile",
		src:      "FROM alpine\nRUN apk add curl\n",
		pattern:  `RUN $A`,
		wantBind: "apk add curl",
	},
}

func TestLanguageMatrixSearchBind(t *testing.T) {
	testutil.SkipIfShort(t, "tree-sitter language matrix")
	for _, c := range languageMatrix {
		t.Run(c.lang, func(t *testing.T) {
			got := run(t, request{langName: c.lang, source: []byte(c.src), pattern: c.pattern})
			if len(got) != 1 {
				t.Fatalf("[%s] want 1 match, got %d: %+v", c.lang, len(got), got)
			}
			if bind := got[0].Bindings["A"]; bind != c.wantBind {
				t.Fatalf("[%s] capture A = %q, want %q", c.lang, bind, c.wantBind)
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

// A sequence capture keeps every argument, and every occurrence is found, in
// several grammar families.
func TestCapturesAcrossLanguages(t *testing.T) {
	for _, c := range []struct {
		lang, src, pattern string
		want               []map[string]string
	}{
		{"go", "package main\n\nfunc main() {\n\tswap(a, b)\n}\n", `swap($X, $Y)`, []map[string]string{{"X": "a", "Y": "b"}}},
		{"python", "log(1, 2, 3)\n", `log($$$ARGS)`, []map[string]string{{"ARGS": "1, 2, 3"}}},
		{"typescript", "call(a, b, c);\n", `call($$$ARGS)`, []map[string]string{{"ARGS": "a, b, c"}}},
		{"rust", "fn m() {\n    sum(1, 2, 3);\n}\n", `sum($$$ARGS)`, []map[string]string{{"ARGS": "1, 2, 3"}}},
		{"javascript", "foo(1);\nfoo(2);\nfoo(3);\n", `foo($A)`, []map[string]string{{"A": "1"}, {"A": "2"}, {"A": "3"}}},
		{"python", "print(a)\nprint(b)\n", `print($A)`, []map[string]string{{"A": "a"}, {"A": "b"}}},
	} {
		t.Run(c.lang+" "+c.pattern, func(t *testing.T) {
			var got []map[string]string
			for _, match := range run(t, request{langName: c.lang, source: []byte(c.src), pattern: c.pattern}) {
				got = append(got, match.Bindings)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("captures = %v, want %v", got, c.want)
			}
		})
	}
}
