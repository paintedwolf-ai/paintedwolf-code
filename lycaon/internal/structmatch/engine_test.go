package structmatch

import (
	"errors"
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/odvcencio/gotreesitter"
)

// found is one match as the matcher saw it.
type found struct {
	Text     string
	Bindings map[string]string
}

func run(t *testing.T, req request) []found {
	t.Helper()
	var out []found
	err := search(t.Context(), req, func(n *gotreesitter.Node, env *matchEnv) {
		match := found{Text: n.Text(env.src), Bindings: maps.Clone(env.single)}
		for name, nodes := range env.multi {
			match.Bindings[name] = ""
			if len(nodes) > 0 {
				match.Bindings[name] = string(env.src[nodes[0].StartByte():nodes[len(nodes)-1].EndByte()])
			}
		}
		out = append(out, match)
	})
	testutil.FailErr(t, "search", err)
	return out
}

func TestSearchGoCallSingleMetaVar(t *testing.T) {
	src := []byte("package main\n\nfunc main() {\n\tfmt.Println(\"a\")\n\tfmt.Println(\"b\")\n}\n")
	res := run(t, request{langName: "go", source: src, pattern: `fmt.Println($A)`})
	if len(res) != 2 {
		t.Fatalf("want 2 matches, got %d: %+v", len(res), res)
	}
	if got := res[0].Bindings["A"]; got != `"a"` {
		t.Fatalf("first binding A = %q, want %q", got, `"a"`)
	}
	if got := res[1].Bindings["A"]; got != `"b"` {
		t.Fatalf("second binding A = %q, want %q", got, `"b"`)
	}
}

func TestEllipsisCapturesArgs(t *testing.T) {
	src := []byte("package main\n\nfunc main() {\n\tfoo(1, 2, 3)\n}\n")
	res := run(t, request{langName: "go", source: src, pattern: `foo($$$ARGS)`})
	if len(res) != 1 {
		t.Fatalf("want 1 match, got %d", len(res))
	}
	if got := res[0].Bindings["ARGS"]; got != "1, 2, 3" {
		t.Fatalf("ARGS = %q, want %q", got, "1, 2, 3")
	}
}

func TestConsistentMetaVarBinding(t *testing.T) {
	// Repeated metavariables bind identical source text.
	src := []byte("package main\n\nfunc f() {\n\t_ = x == x\n\t_ = y == z\n}\n")
	res := run(t, request{langName: "go", source: src, pattern: `$A == $A`})
	if len(res) != 1 {
		t.Fatalf("want 1 match (x == x only), got %d: %+v", len(res), res)
	}
	if got := res[0].Bindings["A"]; got != "x" {
		t.Fatalf("A = %q, want x", got)
	}
}

func TestTerminalDoesNotOverMatch(t *testing.T) {
	// Concrete operators constrain the match.
	src := []byte("package main\n\nfunc f() {\n\t_ = a + b\n\t_ = a - b\n}\n")
	res := run(t, request{langName: "go", source: src, pattern: `$X + $Y`})
	if len(res) != 1 {
		t.Fatalf("want 1 match (the + only), got %d", len(res))
	}
}

func TestTypeScriptUsesDollarExpando(t *testing.T) {
	src := []byte("const a = foo(1);\nconst b = foo(2);\n")
	res := run(t, request{langName: "typescript", source: src, pattern: `foo($A)`})
	if len(res) != 2 {
		t.Fatalf("want 2 matches, got %d", len(res))
	}
}

func TestFilenameDetection(t *testing.T) {
	src := []byte("package main\n\nfunc main() {\n\tfmt.Println(1)\n}\n")
	res := run(t, request{filename: "main.go", source: src, pattern: `fmt.Println($A)`})
	if len(res) != 1 {
		t.Fatalf("want 1 match, got %d", len(res))
	}
}

func TestValidatePatternDistinguishesPatternFromGrammar(t *testing.T) {
	if err := ValidatePattern(t.Context(), "go", ""); !errors.Is(err, errPatternNotFaithful) {
		t.Fatalf("empty pattern: %v", err)
	}
	var unknown *ErrLanguageUnknown
	if err := ValidatePattern(t.Context(), "unknown-grammar", "f($A)"); !errors.As(err, &unknown) {
		t.Fatalf("unknown grammar: %v", err)
	}
}
