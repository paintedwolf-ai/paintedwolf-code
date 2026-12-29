package forbiddencalls

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var sbplPathRules = []invariants.Invariant{{
	// Every macOS Seatbelt path filter is encoded through sbplPathRuleWriter so
	// ordinary valid-UTF-8 paths stay inline while special syntax bytes and
	// invalid UTF-8 pass through sandbox_init_with_parameters.
	Name: "sbpl-path-rules-use-single-encoder",
	Anchors: []invariants.Anchor{
		invariants.GoPath("internal/confine/sbpl_paths_darwin.go"),
		invariants.Decl("internal/confine", "sbplPathRuleWriter"),
	},
	Check: checkSBPLPathRules,
}}

var forbiddenSBPLPathForms = []string{
	"(subpath ",
	"(subpath\"",
	"(literal ",
	"(literal\"",
	"(param ",
	"(param\"",
}

func checkSBPLPathRules(r *invariants.Run) {
	for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg") {
		inConfine := invariants.Under(f, "internal/confine")
		isEncoder := f.Rel == "internal/confine/sbpl_paths_darwin.go"
		isSeatbelt := f.Rel == "internal/confine/seatbelt_darwin.go"

		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.BasicLit:
				if node.Kind != token.STRING {
					return true
				}
				val, err := strconv.Unquote(node.Value)
				if err != nil {
					return true
				}
				if !inConfine && strings.Contains(val, "(version 1)") {
					r.ReportAt(node.Pos(), "Seatbelt profile source outside internal/confine; build profiles through internal/confine")
				}
				if inConfine && !isEncoder {
					for _, form := range forbiddenSBPLPathForms {
						if strings.Contains(val, form) {
							r.ReportAt(node.Pos(), "direct SBPL path filter %q outside internal/confine/sbpl_paths_darwin.go; encode paths through sbplPathRuleWriter", form)
							break
						}
					}
				}
			case *ast.SelectorExpr:
				if ident, ok := node.X.(*ast.Ident); ok && ident.Name == "C" {
					if node.Sel.Name == "sandbox_init" {
						r.ReportAt(node.Pos(), "C.sandbox_init expands ${...} in path filters; use sandbox_init_with_parameters in internal/confine/seatbelt_darwin.go")
					}
					if node.Sel.Name == "sandbox_init_with_parameters" && !isSeatbelt {
						r.ReportAt(node.Pos(), "sandbox_init_with_parameters outside internal/confine/seatbelt_darwin.go")
					}
				}
			}
			return true
		})

		for _, cg := range f.Syntax().Comments {
			for _, c := range cg.List {
				if containsIdentCall(c.Text, "sandbox_init") {
					r.ReportAt(c.Pos(), "sandbox_init expands ${...} in path filters; use sandbox_init_with_parameters in internal/confine/seatbelt_darwin.go")
				}
				if !isSeatbelt && containsIdentCall(c.Text, "sandbox_init_with_parameters") {
					r.ReportAt(c.Pos(), "sandbox_init_with_parameters outside internal/confine/seatbelt_darwin.go")
				}
			}
		}
	}
}

func containsIdentCall(text, ident string) bool {
	needle := ident + "("
	for start := 0; start < len(text); {
		idx := strings.Index(text[start:], needle)
		if idx < 0 {
			return false
		}
		pos := start + idx
		if pos == 0 || !isIdentChar(text[pos-1]) {
			return true
		}
		start = pos + len(needle)
	}
	return false
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}
