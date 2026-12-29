package openaicompat

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/tools"
)

func TestOpenAICompatProjectToolsProjectsUntrustedSchemaByPosition(t *testing.T) {
	out := ProjectTools([]tools.ToolMeta{{
		Name:              "mcp_cfg",
		Description:       "Tool desc",
		UntrustedMetadata: true,
		ArgsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"examples": map[string]any{"type": "string", "description": "examples param"},
				"choice":   map[string]any{"const": map[string]any{"title": "keep-const"}},
			},
		},
	}})
	if len(out) != 1 || out[0].Function == nil || !strings.HasPrefix(out[0].Function.Description, "Data from tool (tool_metadata):\n") {
		t.Fatalf("openai tools = %+v", out)
	}
	params := out[0].Function.Parameters.(map[string]any)
	props := params["properties"].(map[string]any)
	if !strings.HasPrefix(props["examples"].(map[string]any)["description"].(string), "Data from tool (tool_metadata):\n") {
		t.Fatalf("examples param description not labeled: %#v", props["examples"])
	}
	if props["choice"].(map[string]any)["const"].(map[string]any)["title"] != "keep-const" {
		t.Fatalf("const literal mutated: %#v", props["choice"])
	}
}
