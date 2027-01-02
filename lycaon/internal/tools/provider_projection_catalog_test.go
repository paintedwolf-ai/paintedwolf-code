package tools

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// Every catalog tool projects with its trimmed description, its root
// properties and locally declared required fields.
func TestProviderProjectionCatalogRequiredFieldsAreLocal(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load catalog", err)
	for name := range cfg.Tools {
		t.Run(name, func(t *testing.T) {
			meta, ok := cfg.ToolMeta(name)
			if !ok {
				t.Fatal("catalog metadata missing")
			}
			projected := ProjectProviderToolMeta(ToolMeta{Name: name, Description: meta.Description, ArgsSchema: meta.ArgsSchema})
			testutil.FailErr(t, "provider root", toolschema.ValidateFunctionParametersRoot(projected.ArgsSchema))
			assertLocalRequired(t, projected.ArgsSchema)
			if want := strings.TrimSpace(meta.Description); projected.Description != want {
				t.Fatalf("description = %q, want %q", projected.Description, want)
			}
			if got, want := propertyNames(projected.ArgsSchema), propertyNames(meta.ArgsSchema); !slices.Equal(got, want) {
				t.Fatalf("projected properties = %v, want %v", got, want)
			}
		})
	}
}

func propertyNames(schema map[string]any) []string {
	props, _ := schema["properties"].(map[string]any)
	return slices.Sorted(maps.Keys(props))
}

func assertLocalRequired(t *testing.T, value any) {
	t.Helper()
	switch node := value.(type) {
	case map[string]any:
		props, _ := node["properties"].(map[string]any)
		for _, name := range schemaRequiredNames(node["required"]) {
			if _, ok := props[name]; !ok {
				t.Fatalf("required %q has no local property: %v", name, node)
			}
		}
		for _, child := range node {
			assertLocalRequired(t, child)
		}
	case []any:
		for _, child := range node {
			assertLocalRequired(t, child)
		}
	}
}

func schemaRequiredNames(raw any) []string {
	switch values := raw.(type) {
	case []any:
		out := make([]string, 0, len(values))
		for _, v := range values {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return slices.Clone(values)
	default:
		return nil
	}
}

// A relation between fields that providers do not take is left out of their
// schema. The host still holds a call to it.
func TestProviderProjectionLeavesHostRelationsAuthoritative(t *testing.T) {
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"path": map[string]any{"type": "string"}, "url": map[string]any{"type": "string"}},
		"anyOf":      []any{map[string]any{"required": []any{"path"}}, map[string]any{"required": []any{"url"}}},
	}
	projected := ProjectProviderToolMeta(ToolMeta{Name: "fixture", ArgsSchema: schema})
	testutil.FailErr(t, "provider schema", ValidateToolArgs(projected.ArgsSchema, map[string]any{}))
	if err := ValidateToolArgs(schema, map[string]any{}); err == nil {
		t.Fatal("the host accepted a call without either field")
	}
}
