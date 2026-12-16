package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWireConstantsReachGoAndDenFromOneDeclaration(t *testing.T) {
	t.Parallel()
	source := []byte(`components:
  schemas:
    ChosenMode:
      type: string
      const: standard
      x-wire-constant: true
      x-go-name: ChosenModeID
      description: The mode a request selects
        when it names none.
`)
	goSource, err := renderGoDTOs(source)
	testutil.FailErr(t, "generate Go", err)
	file, err := parser.ParseFile(token.NewFileSet(), "types.go", goSource, parser.ParseComments)
	testutil.FailErr(t, "parse Go", err)
	values := map[string]string{}
	ast.Inspect(file, func(node ast.Node) bool {
		if spec, ok := node.(*ast.ValueSpec); ok {
			value, err := strconv.Unquote(spec.Values[0].(*ast.BasicLit).Value)
			testutil.FailErr(t, "read constant", err)
			values[spec.Names[0].Name] = value
		}
		return true
	})
	if len(values) != 1 || values["ChosenModeID"] != "standard" {
		t.Fatalf("Go constants: %v", values)
	}
	tsSource, err := renderSchemaBounds([]byte(string(source) + `    Bounded:
      x-export-bounds: true
      properties:
        size: {minimum: 1}
`))
	testutil.FailErr(t, "generate Den", err)
	if !strings.Contains(string(tsSource), "export const SCHEMA_CONSTANTS = {\n  ChosenMode: \"standard\",\n} as const;\n") {
		t.Fatalf("Den constants:\n%s", tsSource)
	}
}

func TestWireConstantsRefuseNonStringValues(t *testing.T) {
	t.Parallel()
	for name, schema := range map[string]string{
		"no const":   "{type: string, x-wire-constant: true}",
		"not string": "{type: integer, const: 3, x-wire-constant: true}",
		"bad name":   "{type: string, const: a, x-wire-constant: true, x-go-name: lower}",
	} {
		if _, err := loadWireConstants([]byte("components:\n  schemas:\n    Value: " + schema + "\n")); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}
