package secretmatch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every declared ApprovalSecretSurface wire constant requires a ScreenSurface binding and presentation facts.
func TestEveryDeclaredSurfaceHasFacts(t *testing.T) {
	fset := token.NewFileSet()
	wireFile, err := parser.ParseFile(fset, filepath.Join("..", "..", "pkg", "api", "checkpoint_types.go"), nil, 0)
	testutil.FailErr(t, "parse pkg/api/checkpoint_types.go", err)

	wireDeclared := map[string]ScreenSurface{}
	declared := map[ScreenSurface]string{}
	ast.Inspect(wireFile, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || len(spec.Values) != 1 {
			return true
		}
		typeName, _ := spec.Type.(*ast.Ident)
		if typeName == nil || typeName.Name != "ApprovalSecretSurface" {
			return true
		}
		lit, ok := spec.Values[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		value, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		wireDeclared[spec.Names[0].Name] = ScreenSurface(value)
		declared[ScreenSurface(value)] = spec.Names[0].Name
		return true
	})
	if len(declared) == 0 {
		t.Fatal("no ApprovalSecretSurface constants found; the scan stopped seeing its subject")
	}

	askFile, err := parser.ParseFile(fset, "ask.go", nil, 0)
	testutil.FailErr(t, "parse ask.go", err)
	bound := map[ScreenSurface]string{}
	ast.Inspect(askFile, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || len(spec.Values) != 1 {
			return true
		}
		typeName, _ := spec.Type.(*ast.Ident)
		if typeName == nil || typeName.Name != "ScreenSurface" {
			return true
		}
		call, ok := spec.Values[0].(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		sel, ok := call.Args[0].(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if surface, found := wireDeclared[sel.Sel.Name]; found {
			bound[surface] = spec.Names[0].Name
		}
		return true
	})
	if len(bound) == 0 {
		t.Fatal("no ScreenSurface bindings found in ask.go; the scan stopped seeing its subject")
	}
	for surface, constName := range declared {
		if _, ok := bound[surface]; !ok {
			t.Errorf("%s (%q) has no ScreenSurface binding in ask.go", constName, surface)
		}
		if _, ok := surfaceFacts[surface]; !ok {
			t.Errorf("%s (%q) has no entry in surfaceFacts", constName, surface)
		}
	}
	for surface := range surfaceFacts {
		if _, ok := declared[surface]; !ok {
			t.Errorf("surfaceFacts names %q, which is not a declared ApprovalSecretSurface", surface)
		}
	}
}

// Redaction support and its explanation are mutually exclusive.
func TestSurfaceRedactionIsExactlyOneAnswer(t *testing.T) {
	for surface := range surfaceFacts {
		if strings.TrimSpace(surface.Label()) == "" {
			t.Errorf("%q has no label", surface)
		}
		note := strings.TrimSpace(surface.RedactionNote())
		if surface.CanRedact() != (note == "") {
			t.Errorf("%q: CanRedact=%v note=%q", surface, surface.CanRedact(), note)
		}
	}
}

// Unknown surfaces default to non-redactable.
func TestUnknownSurfaceFallsBackToStatedNoRedaction(t *testing.T) {
	unknown := ScreenSurface("surface_nobody_declared")
	if unknown.CanRedact() {
		t.Error("an unlisted surface claimed rewrite safety")
	}
	if strings.TrimSpace(unknown.RedactionNote()) == "" {
		t.Error("an unlisted surface dropped redaction without saying why")
	}
	if unknown.Label() != string(unknown) {
		t.Errorf("label = %q, want the identifier itself", unknown.Label())
	}
}
