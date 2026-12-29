package vertexexpress

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/tools"
)

func TestVertexExpressToolsProjectsUntrustedSchemaByPosition(t *testing.T) {
	out := ProjectTools([]tools.ToolMeta{{
		Name:              "mcp_cfg",
		Description:       "Tool desc",
		UntrustedMetadata: true,
		ArgsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"examples": map[string]any{"type": "string", "description": "examples param"},
				"choice":   map[string]any{"default": map[string]any{"description": "keep-default"}},
			},
		},
	}})
	if len(out) != 1 || len(out[0].FunctionDeclarations) != 1 {
		t.Fatalf("vertexexpress tools = %+v", out)
	}
	decl := out[0].FunctionDeclarations[0]
	if !strings.HasPrefix(decl.Description, "Data from tool (tool_metadata):\n") {
		t.Fatalf("vertexexpress description = %q", decl.Description)
	}
	props := decl.Parameters["properties"].(map[string]any)
	if !strings.HasPrefix(props["examples"].(map[string]any)["description"].(string), "Data from tool (tool_metadata):\n") {
		t.Fatalf("examples param description not labeled: %#v", props["examples"])
	}
	if props["choice"].(map[string]any)["default"].(map[string]any)["description"] != "keep-default" {
		t.Fatalf("default literal mutated: %#v", props["choice"])
	}
}
