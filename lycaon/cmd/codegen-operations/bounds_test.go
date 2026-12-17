package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSchemaBoundsProjectDeclaredBoundsOfMarkedSchemas(t *testing.T) {
	t.Parallel()
	source := []byte(`components:
  schemas:
    Unmarked:
      type: object
      properties:
        size: {type: integer, minimum: 1}
    Request:
      type: object
      x-export-bounds: true
      properties:
        name: {type: string, minLength: 1, maxLength: 80}
        every: {type: integer, maximum: 10080, minimum: 15, default: 60}
        days: {type: array, minItems: 1, maxItems: 7, items: {type: string}}
        note: {type: string}
`)
	generated, err := renderSchemaBounds(source)
	testutil.FailErr(t, "generate schema bounds", err)
	body := string(generated)
	for _, row := range []string{
		"  Request: {\n",
		"    name: { minLength: 1, maxLength: 80 },\n",
		"    every: { minimum: 15, maximum: 10080, default: 60 },\n",
		"    days: { minItems: 1, maxItems: 7 },\n",
	} {
		if !strings.Contains(body, row) {
			t.Fatalf("generated bounds lack %q:\n%s", row, body)
		}
	}
	for _, absent := range []string{"Unmarked", "note"} {
		if strings.Contains(body, absent) {
			t.Fatalf("generated bounds include %s:\n%s", absent, body)
		}
	}

	goSource, err := renderGoDTOs(source)
	testutil.FailErr(t, "generate Go bounds", err)
	file, err := parser.ParseFile(token.NewFileSet(), "types.go", goSource, 0)
	testutil.FailErr(t, "parse Go bounds", err)
	got := map[string]string{}
	ast.Inspect(file, func(node ast.Node) bool {
		if spec, ok := node.(*ast.ValueSpec); ok {
			got[spec.Names[0].Name] = spec.Values[0].(*ast.BasicLit).Value
		}
		return true
	})
	want := map[string]string{
		"RequestNameMinLength": "1", "RequestNameMaxLength": "80",
		"RequestEveryMin": "15", "RequestEveryMax": "10080", "RequestEveryDefault": "60",
		"RequestDaysMinItems": "1", "RequestDaysMaxItems": "7",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Go bounds: got %v want %v", got, want)
	}
}

func TestSchemaBoundsRefuseMarkedSchemasWithoutBounds(t *testing.T) {
	t.Parallel()
	for name, source := range map[string]string{
		"no properties": "components:\n  schemas:\n    Request: {type: string, x-export-bounds: true}\n",
		"no bounds":     "components:\n  schemas:\n    Request:\n      x-export-bounds: true\n      properties:\n        note: {type: string}\n",
		"not a number":  "components:\n  schemas:\n    Request:\n      x-export-bounds: true\n      properties:\n        size: {minimum: many}\n",
		"text default":  "components:\n  schemas:\n    Request:\n      x-export-bounds: true\n      properties:\n        size: {minimum: 1, default: small}\n",
	} {
		if _, err := renderSchemaBounds([]byte(source)); err == nil {
			t.Fatalf("%s: generation succeeded", name)
		}
	}
}
