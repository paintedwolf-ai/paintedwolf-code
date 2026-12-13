package toolschema_test

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/toolschema"
)

// Every bundled tool states its path arguments, and each names a schema
// argument; loading refuses one that does not.
func TestBundledSchemasDeclarePathArguments(t *testing.T) {
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		t.Fatalf("LoadBundled: %v", err)
	}
	for name, entry := range schemas.Tools {
		if entry.PathArguments == nil {
			t.Errorf("%s declares no path_arguments", name)
		}
	}
}

func TestPathArgumentDeclarationsNameSchemaArguments(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{
		"path":   map[string]any{"type": "string"},
		"copies": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{"from": map[string]any{"type": "string"}}}},
	}}
	for declared, ok := range map[string]bool{"path": true, "copies.[].from": true, "copies": true, "missing": false, "copies.[].to": false, "path.[]": false} {
		data := map[string]any{"description": "probe", "schema": schema, "path_arguments": []string{declared}}
		_, err := parseUnit(t, data)
		if (err == nil) != ok {
			t.Errorf("path_arguments [%s]: err = %v, want accepted %v", declared, err, ok)
		}
	}
}

// Values count under a declared path argument and under any key the schema
// does not define; defined, undeclared values and opaque subtrees do not.
func TestPathArgumentValues(t *testing.T) {
	entry := &toolschema.Entry{
		PathArguments: []string{"path", "copies.[].to"},
		Schema: map[string]any{"properties": map[string]any{
			"path":    map[string]any{"type": "string"},
			"content": map[string]any{"type": "string"},
			"opaque":  map[string]any{"type": "object"},
			"copies": map[string]any{"type": "array", "items": map[string]any{"properties": map[string]any{
				"from": map[string]any{"type": "string"}, "to": map[string]any{"type": "string"},
			}}},
			"list": map[string]any{"type": "array"},
		}},
	}
	args := map[string]any{
		"path":    "declared",
		"content": "defined",
		"opaque":  map[string]any{"inner": "defined"},
		"copies":  []any{map[string]any{"from": "defined", "to": "pair", "extra": "undefined-in-item"}},
		"list":    []any{"defined"},
		"unknown": map[string]any{"deep": []any{"undefined", ""}},
		"strings": []string{"typed-undefined"},
	}
	got := toolschema.PathArgumentValues(entry, args)
	slices.Sort(got)
	want := []string{"declared", "pair", "typed-undefined", "undefined", "undefined-in-item"}
	if !slices.Equal(got, want) {
		t.Errorf("declared entry = %q, want %q", got, want)
	}
	for _, undeclared := range []*toolschema.Entry{nil, {Schema: entry.Schema}} {
		got := toolschema.PathArgumentValues(undeclared, args)
		if len(got) != 9 {
			t.Errorf("undeclared %v = %q, want every string value", undeclared != nil, got)
		}
	}
}

func parseUnit(t *testing.T, unit map[string]any) (toolschema.Entry, error) {
	t.Helper()
	data, err := yaml.Marshal(unit)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return toolschema.ParseEntry("probe", data)
}
