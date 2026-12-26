package main

import (
	"go/ast"
	"go/parser"
	"go/token"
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
    ChosenCount:
      type: integer
      const: 8
      x-wire-constant: true
`)
	goSource, err := renderGoDTOs(source, nil)
	testutil.FailErr(t, "generate Go", err)
	file, err := parser.ParseFile(token.NewFileSet(), "types.go", goSource, parser.ParseComments)
	testutil.FailErr(t, "parse Go", err)
	values := map[string]string{}
	ast.Inspect(file, func(node ast.Node) bool {
		if spec, ok := node.(*ast.ValueSpec); ok {
			values[spec.Names[0].Name] = spec.Values[0].(*ast.BasicLit).Value
		}
		return true
	})
	if len(values) != 2 || values["ChosenModeID"] != `"standard"` || values["ChosenCount"] != "8" {
		t.Fatalf("Go constants: %v", values)
	}
	tsSource, err := renderSchemaBounds([]byte(string(source) + `    Bounded:
      x-export-bounds: true
      properties:
        size: {minimum: 1}
`))
	testutil.FailErr(t, "generate Den", err)
	if !strings.Contains(string(tsSource), "export const SCHEMA_CONSTANTS = {\n  ChosenMode: \"standard\",\n  ChosenCount: 8,\n} as const;\n") {
		t.Fatalf("Den constants:\n%s", tsSource)
	}
}
