package repomap

import (
	"fmt"
	"strings"
	"testing"
)

func TestStructuralUnitsDeduplicateQualifiedKeysAndPreserveSameLineDeclarations(t *testing.T) {
	t.Run("json_nested_repeated_keys_no_bare_duplicate", func(t *testing.T) {
		src := []byte("{\n  \"alpha\": {\n    \"name\": \"one\"\n  },\n  \"beta\": {\n    \"name\": \"two\"\n  }\n}\n")
		out := TagsFromBytes(t.Context(), "config.json", src)
		if out.Failure != nil {
			t.Fatalf("parse failed: %v", out.Failure)
		}
		names := make(map[string]int)
		for _, u := range out.Units {
			if u.Named {
				names[u.Name]++
			}
		}
		if names["alpha.name"] != 1 || names["beta.name"] != 1 {
			t.Fatalf("expected qualified alpha.name and beta.name, got %+v", names)
		}
		if names["name"] != 0 {
			t.Fatalf("bare duplicate 'name' must not survive alongside qualified keys: %+v", names)
		}
	})

	t.Run("yaml_nested_repeated_keys_no_bare_duplicate", func(t *testing.T) {
		src := []byte("alpha:\n  name: one\nbeta:\n  name: two\n")
		out := TagsFromBytes(t.Context(), "config.yaml", src)
		if out.Failure != nil {
			t.Fatalf("parse failed: %v", out.Failure)
		}
		names := make(map[string]int)
		for _, u := range out.Units {
			if u.Named {
				names[u.Name]++
			}
		}
		if names["alpha.name"] != 1 || names["beta.name"] != 1 {
			t.Fatalf("expected qualified alpha.name and beta.name, got %+v", names)
		}
		if names["name"] != 0 {
			t.Fatalf("bare duplicate 'name' must not survive alongside qualified keys: %+v", names)
		}
	})

	t.Run("distinct_declarations_sharing_one_line_preserved", func(t *testing.T) {
		src := []byte("package p\nfunc first() {} func second() {}\n")
		out := TagsFromBytes(t.Context(), "one_line.go", src)
		if out.Failure != nil {
			t.Fatalf("parse failed: %v", out.Failure)
		}
		found := make(map[string]bool)
		for _, u := range out.Units {
			if u.Named && u.FirstLine == 2 && u.LastLine == 2 {
				found[u.Name] = true
			}
		}
		if !found["first"] || !found["second"] {
			t.Fatalf("both same-line declarations must be preserved, got %+v (units=%+v)", found, out.Units)
		}
	})
}

func TestCompiledGrammarContractsAcrossLanguageFamilies(t *testing.T) {
	hasDef := func(out FileTagOutcome, name string) bool {
		for _, d := range out.Definitions {
			if d.Name == name {
				return true
			}
		}
		return false
	}
	hasCall := func(out FileTagOutcome, name string) bool {
		for _, c := range out.Calls {
			if c.Name == name {
				return true
			}
		}
		return false
	}

	t.Run("construction_vs_declaration_java_csharp_apex", func(t *testing.T) {
		cases := []struct {
			file string
			pos  string
			neg  string
		}{
			{
				file: "Widget.java",
				pos:  "class Widget { Widget() {} void run() { new Widget(); } }\n",
				neg:  "class Widget { Widget() {} }\n",
			},
			{
				file: "Widget.cs",
				pos:  "class Widget { public Widget() {} void Run() { var w = new Widget(); } }\n",
				neg:  "class Widget { public Widget() {} }\n",
			},
			{
				file: "Widget.cls",
				pos:  "public class Widget { public Widget() {} void run() { Widget w = new Widget(); } }\n",
				neg:  "public class Widget { public Widget() {} }\n",
			},
		}
		for _, tc := range cases {
			posOut := TagsFromBytes(t.Context(), tc.file, []byte(tc.pos))
			if posOut.Failure != nil || !hasDef(posOut, "Widget") || !hasCall(posOut, "Widget") {
				t.Fatalf("%s positive construction failed: fail=%v defs=%+v calls=%+v", tc.file, posOut.Failure, posOut.Definitions, posOut.Calls)
			}
			negOut := TagsFromBytes(t.Context(), tc.file, []byte(tc.neg))
			if negOut.Failure != nil || !hasDef(negOut, "Widget") || hasCall(negOut, "Widget") {
				t.Fatalf("%s negative declaration must not emit call: fail=%v calls=%+v", tc.file, negOut.Failure, negOut.Calls)
			}
		}
	})

	t.Run("pointers_and_qualified_definitions_c_cpp", func(t *testing.T) {
		cOut := TagsFromBytes(t.Context(), "node.c", []byte("int *make_node(int x) { return 0; }\nint **make_table(void) { return 0; }\n"))
		if cOut.Failure != nil || !hasDef(cOut, "make_node") || !hasDef(cOut, "make_table") {
			t.Fatalf("C pointer-returning definitions missed: fail=%v defs=%+v", cOut.Failure, cOut.Definitions)
		}
		cppOut := TagsFromBytes(t.Context(), "engine.cpp", []byte("void Engine::run() {}\nint *Engine::alloc() { return 0; }\nint &Engine::ref(int &x) { return x; }\n"))
		if cppOut.Failure != nil || !hasDef(cppOut, "run") || !hasDef(cppOut, "alloc") || !hasDef(cppOut, "ref") {
			t.Fatalf("C++ qualified/pointer/ref definitions missed: fail=%v defs=%+v", cppOut.Failure, cppOut.Definitions)
		}
	})

	t.Run("guarded_heads_elixir_julia", func(t *testing.T) {
		exOut := TagsFromBytes(t.Context(), "calc.ex", []byte("defmodule Calc do\n  def compute(x) when is_integer(x) do\n    helper(x)\n  end\nend\n"))
		if exOut.Failure != nil || !hasDef(exOut, "compute") || hasCall(exOut, "compute") || !hasCall(exOut, "helper") {
			t.Fatalf("Elixir guarded head failed: fail=%v defs=%+v calls=%+v", exOut.Failure, exOut.Definitions, exOut.Calls)
		}
		jlOut := TagsFromBytes(t.Context(), "calc.jl", []byte("function compute(x::T) where T\n  return helper(x)\nend\nfunction typed_fn(x::Int)::Int\n  return x\nend\n"))
		if jlOut.Failure != nil || !hasDef(jlOut, "compute") || !hasDef(jlOut, "typed_fn") || hasCall(jlOut, "compute") || !hasCall(jlOut, "helper") {
			t.Fatalf("Julia guarded/typed head failed: fail=%v defs=%+v calls=%+v", jlOut.Failure, jlOut.Definitions, jlOut.Calls)
		}
	})

	t.Run("list_forms_vs_invocation_clojure_commonlisp", func(t *testing.T) {
		cljOut := TagsFromBytes(t.Context(), "core.clj", []byte("(defn run [x] (let [a '(quoted-sym 1) b (quote (quoted-two 2))] (live-call x)))\n"))
		if cljOut.Failure != nil || !hasCall(cljOut, "live-call") || hasCall(cljOut, "quoted-sym") || hasCall(cljOut, "quoted-two") {
			t.Fatalf("Clojure list vs invocation failed: fail=%v calls=%+v", cljOut.Failure, cljOut.Calls)
		}
		clOut := TagsFromBytes(t.Context(), "core.lisp", []byte("(defun run (param-sym x)\n  (let ((bound-sym (init-call x)))\n    '(quoted-sym 1)\n    (live-call bound-sym)))\n"))
		if clOut.Failure != nil || !hasCall(clOut, "live-call") || !hasCall(clOut, "init-call") || hasCall(clOut, "param-sym") || hasCall(clOut, "bound-sym") || hasCall(clOut, "quoted-sym") {
			t.Fatalf("Common Lisp list vs invocation failed: fail=%v calls=%+v", clOut.Failure, clOut.Calls)
		}
	})
}

func TestStructuralUnitCapBelowAtAndBeyondBound(t *testing.T) {
	makeJSON := func(n int) []byte {
		var b strings.Builder
		b.WriteString("{\n")
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteString(",\n")
			}
			fmt.Fprintf(&b, "  \"k%04d\": %d", i, i)
		}
		b.WriteString("\n}\n")
		return []byte(b.String())
	}

	// Below bound: 100 pairs + 1 outer object = 101 units.
	below := TagsFromBytes(t.Context(), "below.json", makeJSON(100))
	if below.Failure != nil || below.UnitsTruncated || len(below.Units) != 101 {
		t.Fatalf("below bound: fail=%v truncated=%v len=%d", below.Failure, below.UnitsTruncated, len(below.Units))
	}

	// Exactly at 4,096 bound: 4,095 pairs + 1 outer object = 4,096 units.
	at := TagsFromBytes(t.Context(), "at.json", makeJSON(maxStructuralUnits-1))
	if at.Failure != nil || at.UnitsTruncated || len(at.Units) != maxStructuralUnits {
		t.Fatalf("at bound: fail=%v truncated=%v len=%d", at.Failure, at.UnitsTruncated, len(at.Units))
	}

	// Beyond 4,096 bound: 4,100 pairs + 1 outer object = 4,101 > 4,096.
	beyond := TagsFromBytes(t.Context(), "beyond.json", makeJSON(maxStructuralUnits+4))
	if beyond.Failure != nil || !beyond.UnitsTruncated || len(beyond.Units) != maxStructuralUnits {
		t.Fatalf("beyond bound: fail=%v truncated=%v len=%d", beyond.Failure, beyond.UnitsTruncated, len(beyond.Units))
	}
	// Definitions are unaffected by the structural-unit cap.
	if len(beyond.Definitions) != maxStructuralUnits+4 {
		t.Fatalf("definitions must remain unaffected by structural-unit cap: got %d, want %d", len(beyond.Definitions), maxStructuralUnits+4)
	}
}
