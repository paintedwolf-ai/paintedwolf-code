package bedrock

import (
	"encoding/json"
	"strings"
	"testing"

	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestBedrockToolConfigProjectsUntrustedSchemaByPosition(t *testing.T) {
	cfg := bedrockToolConfig([]tools.ToolMeta{{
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
	if cfg == nil || len(cfg.Tools) != 1 {
		t.Fatalf("bedrock tool config = %+v", cfg)
	}
	spec := cfg.Tools[0].(*brtypes.ToolMemberToolSpec).Value
	if !strings.HasPrefix(*spec.Description, "Data from tool (tool_metadata):\n") {
		t.Fatalf("bedrock description = %q", *spec.Description)
	}
	rawJSON, err := spec.InputSchema.(*brtypes.ToolInputSchemaMemberJson).Value.MarshalSmithyDocument()
	testutil.FailErr(t, "marshal bedrock schema", err)
	var params map[string]any
	testutil.FailErr(t, "unmarshal bedrock schema", json.Unmarshal(rawJSON, &params))
	props := params["properties"].(map[string]any)
	if !strings.HasPrefix(props["examples"].(map[string]any)["description"].(string), "Data from tool (tool_metadata):\n") {
		t.Fatalf("examples param description not labeled: %#v", props["examples"])
	}
	if props["choice"].(map[string]any)["default"].(map[string]any)["description"] != "keep-default" {
		t.Fatalf("default literal mutated: %#v", props["choice"])
	}
}
