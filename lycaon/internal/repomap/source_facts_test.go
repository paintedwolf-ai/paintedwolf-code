package repomap

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter/grammars"
)

// A list is a call exactly when evaluating the text would run it. Quoting nests,
// so every order of the operators up to three deep is tried in each language
// that has them.
func TestQuotedListsAreCallsOnlyWhereTheyRun(t *testing.T) {
	type operator struct {
		name string
		wrap string
		// apply moves from one level to the next; data is final.
		apply func(level int, data bool) (int, bool)
	}
	quote := func(level int, data bool) (int, bool) { return level, data || level == 0 }
	quasi := func(level int, data bool) (int, bool) { return level + 1, data }
	unquote := func(level int, data bool) (int, bool) { return max(level-1, 0), data }
	for _, language := range []struct {
		file, define string
		operators    []operator
	}{
		{"q.scm", "(define (m a)\n%s)\n", []operator{
			{"quote", "'(q %s)", quote}, {"quasiquote", "`(q %s)", quasi}, {"unquote", ",%s", unquote},
			{"quote form", "(quote (q %s))", quote}, {"quasiquote form", "(quasiquote (q %s))", quasi}, {"unquote form", "(unquote %s)", unquote},
		}},
		{"q.clj", "(defn m [a]\n%s)\n", []operator{
			{"quote", "'(q %s)", quote}, {"syntax quote", "`(q %s)", quasi}, {"unquote", "~%s", unquote}, {"quote form", "(quote (q %s))", quote},
		}},
		{"q.lisp", "(defun m (a)\n%s)\n", []operator{
			{"quote", "'(q %s)", quote}, {"backquote", "`(q %s)", quasi}, {"comma", ",%s", unquote}, {"quote form", "(quote (q %s))", quote},
		}},
	} {
		var try func(chain []operator)
		try = func(chain []operator) {
			level, data, opened := 0, false, 0
			var names []string
			text := "(target 1)"
			for _, op := range chain {
				names = append(names, op.name)
				if strings.HasPrefix(op.name, "unquote") || op.name == "comma" {
					if opened == 0 {
						return // an unquote outside a template is an error
					}
					opened--
				} else if !strings.HasPrefix(op.name, "quote") {
					opened++
				}
				level, data = op.apply(level, data)
			}
			for _, op := range slices.Backward(chain) {
				text = fmt.Sprintf(op.wrap, text)
			}
			src := fmt.Sprintf(language.define, text)
			out := TagsFromBytes(t.Context(), language.file, []byte(src))
			if out.Failure != nil {
				t.Fatalf("%s %v: %v", language.file, names, out.Failure)
			}
			got := slices.ContainsFunc(out.Calls, func(c CallReference) bool { return c.Name == "target" })
			if want := !data && level == 0; got != want {
				t.Errorf("%s: target in %s counted as a call: %v, runs: %v", language.file, text, got, want)
			}
			if len(chain) < 3 {
				for _, op := range language.operators {
					try(append(slices.Clone(chain), op))
				}
			}
		}
		try(nil)
	}
}

// Two types may each have a method of one name. Changing one is reported, and
// for that one only.
func TestSameNamedMethodsOfTwoTypesAreToldApart(t *testing.T) {
	for file, src := range map[string]string{
		"a.go":    "package p\n\nfunc (a A) Run() {\n\tone()\n}\n\nfunc (b *B[T]) Run() {\n\ttwo()\n}\n",
		"a.js":    "class A {\n  Run() {\n    one();\n  }\n}\nclass B {\n  Run() {\n    two();\n  }\n}\n",
		"b.js":    "class A {\n  Run = () => {\n    one();\n  };\n}\nclass B {\n  Run = () => {\n    two();\n  };\n}\n",
		"a.ts":    "class A {\n  Run = () => {\n    one();\n  };\n}\nclass B {\n  Run = () => {\n    two();\n  };\n}\n",
		"a.py":    "class A:\n    def Run(self):\n        one()\n\nclass B:\n    def Run(self):\n        two()\n",
		"A.java":  "class A {\n  void Run() {\n    one();\n  }\n}\nclass B {\n  void Run() {\n    two();\n  }\n}\n",
		"A.cs":    "class A {\n  void Run() {\n    one();\n  }\n}\nclass B {\n  void Run() {\n    two();\n  }\n}\n",
		"a.rs":    "impl A {\n  fn Run(&self) {\n    one();\n  }\n}\nimpl B {\n  fn Run(&self) {\n    two();\n  }\n}\n",
		"a.kt":    "class A {\n  fun Run() {\n    one()\n  }\n}\nclass B {\n  fun Run() {\n    two()\n  }\n}\n",
		"a.swift": "class A {\n  func Run() {\n    one()\n  }\n}\nextension B {\n  func Run() {\n    two()\n  }\n}\n",
		"a.rb":    "class A\n  def run\n    one()\n  end\nend\nclass B\n  def run\n    two()\n  end\nend\n",
		"a.php":   "<?php\nclass A {\n  function Run() {\n    one();\n  }\n}\nclass B {\n  function Run() {\n    two();\n  }\n}\n",
		"a.scala": "class A {\n  def Run() = {\n    one()\n  }\n}\nobject B {\n  def Run() = {\n    two()\n  }\n}\n",
		"a.dart":  "class A {\n  void Run() {\n    one();\n  }\n}\nclass B {\n  void Run() {\n    two();\n  }\n}\n",
		"a.cpp":   "void A::Run() {\n  one();\n}\nvoid B::Run() {\n  two();\n}\n",
		"b.cpp":   "template <class T>\nT* ns::A<T>::Run(std::string s) {\n  one();\n}\ntemplate <class T>\nT& ns::B<T>::Run(std::string s) {\n  two();\n}\n",
		"b.lua":   "function A:Run()\n  one()\nend\nfunction A.B:Run()\n  two()\nend\n",
		"a.lua":   "function A.Run()\n  one()\nend\nfunction B.Run()\n  two()\nend\n",
		"a.ex":    "defmodule A do\n  def run(x) do\n    one(x)\n  end\nend\ndefmodule B do\n  def run(x) do\n    two(x)\n  end\nend\n",
		"a.jl":    "module A\nfunction Run(x)\n  one(x)\nend\nend\nmodule B\nfunction Run(x)\n  two(x)\nend\nend\n",
		"a.sol":   "contract A {\n  function Run() public {\n    one();\n  }\n}\ncontract B {\n  function Run() public {\n    two();\n  }\n}\n",
	} {
		t.Run(file, func(t *testing.T) {
			before := TagsFromBytes(t.Context(), file, []byte(src))
			after := TagsFromBytes(t.Context(), file, []byte(strings.Replace(src, "two(", "three(", 1)))
			if before.Failure != nil || after.Failure != nil {
				t.Fatalf("parse: %v, %v", before.Failure, after.Failure)
			}
			changed := DiffCallables(before.Language, before.Callables, after.Callables)
			if len(changed) != 1 || changed[0].Kind != CallableBodyChanged || !strings.HasSuffix(strings.ToLower(changed[0].Name), "run") {
				t.Fatalf("changed = %+v; callables = %+v", changed, before.Callables)
			}
		})
	}
}

// A page whose script could not be analyzed keeps its own facts and says that
// the script's are missing.
func TestUnreadScriptIsReported(t *testing.T) {
	src := []byte("<h1>Title</h1>\n<script>\nfunction a() { b(); }\n</script>\n")
	entry := grammars.DetectLanguageByName("html")
	tree, err := tsparse.Parse(t.Context(), entry.Language(), src, tsparse.Analysis)
	testutil.FailErr(t, "parse page", err)
	defer tree.Release()
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, script := range []struct {
		ctx  context.Context
		read bool
	}{{t.Context(), true}, {ended, false}} {
		units, truncated, embedded := extractStructuralUnits(script.ctx, "html", entry.Language(), tree, src, nil)
		if len(units) == 0 {
			t.Fatal("the page lost its own units")
		}
		if (embedded.failure == nil) != script.read || truncated == script.read || (len(embedded.calls) > 0) != script.read {
			t.Fatalf("script read %v: failure %v, truncated %v, calls %v", script.read, embedded.failure, truncated, embedded.calls)
		}
	}
}
