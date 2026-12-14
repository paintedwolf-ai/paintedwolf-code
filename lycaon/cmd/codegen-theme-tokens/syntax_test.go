package main

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/theme"
)

func TestSyntaxAuthorFieldsReachThemeDecoder(t *testing.T) {
	scopes := theme.SyntaxScopes()
	schema := syntaxSchema()
	if len(scopes) == 0 || len(scopes) != len(schema) {
		t.Fatalf("syntax scopes=%d, schema entries=%d", len(scopes), len(schema))
	}
	for _, scope := range scopes {
		entry := schema[scope.ID].(map[string]any)
		var properties map[string]any
		for _, arm := range entry["oneOf"].([]any) {
			object := arm.(map[string]any)
			if object["type"] == "object" && object["additionalProperties"] == false {
				properties = object["properties"].(map[string]any)
			}
		}
		var style contribution.SyntaxEntry
		fields := reflect.TypeOf(style)
		if len(properties) != fields.NumField() {
			t.Fatalf("%s syntax properties = %v, want %v", scope.ID, properties, fields)
		}
		for i := range fields.NumField() {
			field := fields.Field(i)
			key, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
			spec, ok := properties[key].(map[string]any)
			if !ok {
				t.Fatalf("%s missing field %s", scope.ID, key)
			}
			var value any
			switch spec["type"] {
			case "string":
				value = "#aabbcc"
			case "boolean":
				value = true
			default:
				t.Fatalf("%s/%s unexpected property %v", scope.ID, key, spec)
			}
			body, err := yaml.Marshal(map[string]any{"color": "#aabbcc", key: value})
			testutil.FailErr(t, "marshal syntax property", err)
			var decoded contribution.SyntaxEntry
			testutil.FailErr(t, "decode syntax property", yaml.Unmarshal(body, &decoded))
			if reflect.ValueOf(decoded).Field(i).Interface() != value {
				t.Fatalf("%s/%s did not reach %s", scope.ID, key, field.Name)
			}
		}
	}
	var style contribution.SyntaxEntry
	if err := yaml.Unmarshal([]byte("color: '#aabbcc'\nunknown_style: true\n"), &style); err == nil {
		t.Fatal("theme decoder accepted an undeclared syntax field")
	}
}
