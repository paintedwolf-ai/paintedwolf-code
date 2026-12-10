package toolschema_test

import (
	"fmt"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/toolschema"
)

func findEgressKeys(value any, path string, found *[]string) {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if strings.HasPrefix(key, toolschema.EgressKey) {
				*found = append(*found, path+"/"+key)
			}
			findEgressKeys(child, path+"/"+key, found)
		}
	case []any:
		for i, child := range v {
			findEgressKeys(child, fmt.Sprintf("%s/%d", path, i), found)
		}
	}
}

func TestBundledSchemasKeepEgressOutOfModelSchemas(t *testing.T) {
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		t.Fatalf("LoadBundled: %v", err)
	}
	for name := range schemas.Tools {
		meta, _ := schemas.ToolMeta(name)
		var found []string
		findEgressKeys(meta.ArgsSchema, name, &found)
		if len(found) > 0 {
			t.Errorf("model schema keeps egress declarations: %v", found)
		}
	}
}

// egressProperty renders a property with the given declaration keys.
func egressProperty(fields map[string]any) map[string]any {
	property := map[string]any{"type": "string"}
	for key, value := range fields {
		property[key] = value
	}
	return property
}

func parseSchema(t *testing.T, schema map[string]any) (toolschema.Entry, error) {
	t.Helper()
	return parseToolSchema(t, "probe", schema)
}

func parseToolSchema(t *testing.T, name string, schema map[string]any) (toolschema.Entry, error) {
	t.Helper()
	data, err := yaml.Marshal(map[string]any{"description": "probe", "schema": schema})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return toolschema.ParseEntry(name, data)
}

func TestEgressDeclarationGrammar(t *testing.T) {
	egressValues := []any{nil, true, false, "yes"}
	partValues := []any{nil, toolschema.EgressPartHead, toolschema.EgressPartBody, "trailer"}
	whenValues := []any{
		nil,
		map[string]any{"sibling": "mode"},
		map[string]any{"sibling": "mode", "equals": "on"},
		map[string]any{"equals": "on"},
		map[string]any{"sibling": "mode", "unless": "on"},
		map[string]any{"sibling": "mode", "empty": true},
		map[string]any{"sibling": "mode", "empty": false},
		map[string]any{"sibling": "mode", "equals": "on", "empty": true},
		map[string]any{"sibling": ""},
		"mode",
	}
	validWhen := func(when any) bool {
		fields, ok := when.(map[string]any)
		if !ok {
			return false
		}
		for key, value := range fields {
			if key == "empty" {
				if value != true || fields["equals"] != nil {
					return false
				}
				continue
			}
			text, _ := value.(string)
			if (key != "sibling" && key != "equals") || text == "" {
				return false
			}
		}
		return fields["sibling"] != nil
	}
	slotValues := []any{nil, true, false, "yes"}
	for _, egress := range egressValues {
		for _, part := range partValues {
			for _, when := range whenValues {
				for _, slot := range slotValues {
					fields := map[string]any{}
					for key, value := range map[string]any{toolschema.EgressKey: egress, toolschema.EgressPartKey: part, toolschema.EgressWhenKey: when, toolschema.EgressSecretSlotKey: slot} {
						if value != nil {
							fields[key] = value
						}
					}
					var valid bool
					switch egress {
					case nil:
						valid = part == nil && when == nil && slot == nil
					case false:
						valid = part == nil && when == nil && slot == nil
					case true:
						valid = (part == toolschema.EgressPartHead || part == toolschema.EgressPartBody) && (when == nil || validWhen(when)) && (slot == nil || slot == true)
					}
					entry, err := parseSchema(t, map[string]any{"type": "object", "properties": map[string]any{"arg": egressProperty(fields)}})
					if valid != (err == nil) {
						t.Errorf("%v: valid = %v, err = %v", fields, valid, err)
						continue
					}
					if !valid {
						continue
					}
					decl, declared := entry.Egress["arg"]
					if declared != (egress != nil) {
						t.Errorf("%v: declared = %v", fields, declared)
					}
					if declared && (decl.Egress != egress || (decl.Egress && decl.Part != part) || (decl.When != nil) != (when != nil) || decl.SecretSlot != (slot == true)) {
						t.Errorf("%v: declaration = %+v", fields, decl)
					}
				}
			}
		}
	}
}

func TestEgressDeclarationPlacement(t *testing.T) {
	declared := map[string]any{toolschema.EgressKey: false}
	object := func(props map[string]any) map[string]any {
		return map[string]any{"type": "object", "properties": props}
	}
	array := func(props map[string]any) map[string]any {
		return map[string]any{"type": "array", "items": object(props)}
	}
	accepted := map[string]map[string]any{
		"top":    object(map[string]any{"top": egressProperty(declared)}),
		"a.b":    object(map[string]any{"a": object(map[string]any{"b": egressProperty(declared)})}),
		"a.[].b": object(map[string]any{"a": array(map[string]any{"b": egressProperty(declared)})}),
	}
	for key, schema := range accepted {
		entry, err := parseSchema(t, schema)
		if err != nil {
			t.Errorf("%s: %v", key, err)
			continue
		}
		if _, ok := entry.Egress[key]; !ok || len(entry.Egress) != 1 {
			t.Errorf("%s: declarations = %v", key, entry.Egress)
		}
	}
	refused := map[string]map[string]any{
		"root":         egressProperty(declared),
		"items":        object(map[string]any{"a": map[string]any{"type": "array", "items": egressProperty(declared)}}),
		"oneOf branch": object(map[string]any{"a": map[string]any{"oneOf": []any{egressProperty(declared)}}}),
		"oneOf object": object(map[string]any{"a": map[string]any{"oneOf": []any{object(map[string]any{"b": egressProperty(declared)})}}}),
		"beneath declared": object(map[string]any{"a": map[string]any{
			toolschema.EgressKey: false, "type": "object", "properties": map[string]any{"b": egressProperty(declared)},
		}}),
		"part on root": map[string]any{
			"type": "object", toolschema.EgressPartKey: toolschema.EgressPartHead,
		},
		"part on items": object(map[string]any{"a": map[string]any{
			"type": "array", "items": map[string]any{"type": "string", toolschema.EgressPartKey: toolschema.EgressPartHead},
		}}),
	}
	for name, schema := range refused {
		if _, err := parseSchema(t, schema); err == nil {
			t.Errorf("%s: declaration accepted", name)
		}
	}
}

// mapNodes returns every object in value, so a test can change each one.
func mapNodes(value any) []map[string]any {
	var out []map[string]any
	switch v := value.(type) {
	case map[string]any:
		out = append(out, v)
		for _, child := range v {
			out = append(out, mapNodes(child)...)
		}
	case []any:
		for _, child := range v {
			out = append(out, mapNodes(child)...)
		}
	}
	return out
}

func TestSchemaLoadRefusesNullValuedKeys(t *testing.T) {
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		t.Fatalf("LoadBundled: %v", err)
	}
	const probe = "null_probe"
	for name, entry := range schemas.Tools {
		if entry.Schema == nil {
			continue
		}
		if _, err := parseToolSchema(t, name, entry.Schema); err != nil {
			t.Fatalf("%s: shipped schema does not reparse: %v", name, err)
		}
		for i, node := range mapNodes(entry.Schema) {
			node[probe] = nil
			_, err := parseToolSchema(t, name, entry.Schema)
			delete(node, probe)
			if err == nil {
				t.Errorf("%s: null-valued key in object %d accepted", name, i)
			}
		}
	}
}
