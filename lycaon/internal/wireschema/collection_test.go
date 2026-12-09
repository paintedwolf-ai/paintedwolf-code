package wireschema

import (
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCollectionFollowsTypeNullabilityAndShape(t *testing.T) {
	t.Parallel()
	for source, want := range map[string]string{
		"{type: array, items: {type: string}}":                  "array",
		"{type: object, additionalProperties: {type: integer}}": "object",
		"{type: [array], items: {type: string}}":                "array",
		"{type: [array, 'null'], items: {type: string}}":        "",
		"{type: [object, 'null']}":                              "",
		"{$ref: '#/components/schemas/Other'}":                  "",
		"{type: object, properties: {name: {type: string}}}":    "",
		"{type: string}": "",
		"{}":             "",
		"{type: array, x-go-type: json.RawMessage, items: {}}": "array",
	} {
		var schema yaml.Node
		testutil.FailErr(t, "parse "+source, yaml.Unmarshal([]byte(source), &schema))
		got, err := Collection(schema.Content[0])
		testutil.FailErr(t, "classify "+source, err)
		if got != want {
			t.Errorf("%s: got %q, want %q", source, got, want)
		}
	}
}

func TestCollectionRefusesMultipleTypes(t *testing.T) {
	t.Parallel()
	var schema yaml.Node
	testutil.FailErr(t, "parse", yaml.Unmarshal([]byte("{type: [array, object]}"), &schema))
	if _, err := Collection(schema.Content[0]); err == nil {
		t.Fatal("classified a schema with two non-null types")
	}
}
