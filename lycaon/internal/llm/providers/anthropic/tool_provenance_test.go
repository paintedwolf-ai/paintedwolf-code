package anthropic

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/tools"
)

func TestAnthropicProjectToolsProjectsUntrustedSchemaByPosition(t *testing.T) {
	out := ProjectTools([]tools.ToolMeta{{
		Name:              "mcp_cfg",
		Description:       "Tool desc",
		UntrustedMetadata: true,
		ArgsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"examples": map[string]any{"type": "string", "description": "examples param"},
				"choice":   map[string]any{"enum": []any{map[string]any{"title": "keep-enum"}}},
			},
		},
	}})
	if len(out) != 1 || !strings.HasPrefix(out[0].Description, "Data from tool (tool_metadata):\n") {
		t.Fatalf("anthropic tools = %+v", out)
	}
	props := out[0].InputSchema["properties"].(map[string]any)
	if !strings.HasPrefix(props["examples"].(map[string]any)["description"].(string), "Data from tool (tool_metadata):\n") {
		t.Fatalf("examples param description not labeled: %#v", props["examples"])
	}
	if props["choice"].(map[string]any)["enum"].([]any)[0].(map[string]any)["title"] != "keep-enum" {
		t.Fatalf("enum literal mutated: %#v", props["choice"])
	}
}
