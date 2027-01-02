package tools

import (
	"context"
	"testing"
)

func TestRegistryRejectsIncompleteProviderMetadata(t *testing.T) {
	reg := NewDefaultRegistry()
	registerTestDefinition(t, reg, "good", func(_ context.Context, _ map[string]any, _ ToolContext) (string, error) {
		return "", nil
	})
	registerTestDefinition(t, reg, "bad", func(_ context.Context, _ map[string]any, _ ToolContext) (string, error) {
		return "", nil
	})
	bad, _ := reg.Definition("bad")
	bad.Meta = ToolMeta{Name: "bad", Description: "missing schema"}
	if err := reg.RegisterDefinition(bad); err == nil {
		t.Fatal("missing schema was published")
	}
}
