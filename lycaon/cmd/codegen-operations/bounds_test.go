package main

import (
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
      x-den-bounds: true
      properties:
        name: {type: string, minLength: 1, maxLength: 80}
        every: {type: integer, maximum: 10080, minimum: 15}
        days: {type: array, minItems: 1, maxItems: 7, items: {type: string}}
        note: {type: string}
`)
	generated, err := renderSchemaBounds(source)
	testutil.FailErr(t, "generate schema bounds", err)
	body := string(generated)
	for _, row := range []string{
		"  Request: {\n",
		"    name: { minLength: 1, maxLength: 80 },\n",
		"    every: { minimum: 15, maximum: 10080 },\n",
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
}

func TestSchemaBoundsRefuseMarkedSchemasWithoutBounds(t *testing.T) {
	t.Parallel()
	for name, source := range map[string]string{
		"no properties": "components:\n  schemas:\n    Request: {type: string, x-den-bounds: true}\n",
		"no bounds":     "components:\n  schemas:\n    Request:\n      x-den-bounds: true\n      properties:\n        note: {type: string}\n",
		"not a number":  "components:\n  schemas:\n    Request:\n      x-den-bounds: true\n      properties:\n        size: {minimum: many}\n",
	} {
		if _, err := renderSchemaBounds([]byte(source)); err == nil {
			t.Fatalf("%s: generation succeeded", name)
		}
	}
}
