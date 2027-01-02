package nativegen

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNativeGenRenderRequestProjectsUntrustedSchemaByPosition(t *testing.T) {
	req, err := prepareRender(modelcall.CompletionRequest{
		Model:        "local",
		ToolProtocol: modelcall.ToolProtocolNative,
		Messages:     []api.Message{{Role: api.MessageRoleUser, Content: "hi"}},
		Tools: []tools.ToolMeta{{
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
		}},
	})
	testutil.FailErr(t, "buildRenderRequest", err)
	if len(req.Tools) != 1 || !strings.HasPrefix(req.Tools[0].Function.Description, "Data from tool (tool_metadata):\n") {
		t.Fatalf("nativegen tools = %+v", req.Tools)
	}
	props := req.Tools[0].Function.Parameters["properties"].(map[string]any)
	if !strings.HasPrefix(props["examples"].(map[string]any)["description"].(string), "Data from tool (tool_metadata):\n") {
		t.Fatalf("examples param description not labeled: %#v", props["examples"])
	}
	if props["choice"].(map[string]any)["enum"].([]any)[0].(map[string]any)["title"] != "keep-enum" {
		t.Fatalf("enum literal mutated: %#v", props["choice"])
	}
}
