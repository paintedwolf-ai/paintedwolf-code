package bedrock

import (
	"testing"

	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBedrockBuildConverseInputStripsPerceiveImages(t *testing.T) {
	png := tinyPNG(t)
	req := modelcall.CompletionRequest{
		Model: "amazon.nova-pro-v1:0",
		Messages: []api.Message{
			{Role: api.MessageRoleUser, Content: "check"},
			{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call-1", Name: "capture_page"}}},
			{Role: api.MessageRoleTool, Content: "captured", ToolResult: &api.ToolResult{
				ToolCallID: "call-1",
				Content:    "captured",
				Visual:     &api.VisualArtifact{ID: "art-1", Mime: "image/png", Bytes: png, Perceive: true},
			}},
		},
	}

	// Nonvision model: builder must retain tool result text and strip the image block.
	nonVision := New("bedrock", "us-east-1", "", []modelinfo.Entry{{ID: "amazon.nova-pro-v1:0"}})
	inOff := nonVision.buildConverseInput(req, req.Model)
	lastOff := inOff.Messages[len(inOff.Messages)-1]
	resOff, ok := lastOff.Content[0].(*brtypes.ContentBlockMemberToolResult)
	if !ok {
		t.Fatalf("nonvision last block = %T, want tool result", lastOff.Content[0])
	}
	if len(resOff.Value.Content) != 1 {
		t.Fatalf("nonvision tool result content blocks = %d, want 1 text-only block (%+v)", len(resOff.Value.Content), resOff.Value.Content)
	}
	if _, isText := resOff.Value.Content[0].(*brtypes.ToolResultContentBlockMemberText); !isText {
		t.Fatalf("nonvision tool result block = %T, want text", resOff.Value.Content[0])
	}

	// Vision-capable model: builder must retain both text and image block.
	visionOn := New("bedrock", "us-east-1", "", []modelinfo.Entry{{
		ID:           "amazon.nova-pro-v1:0",
		Capabilities: modelinfo.ModelCapabilities{Vision: modelinfo.Evidence(modelinfo.CapabilitySupported, "test")},
	}})
	inOn := visionOn.buildConverseInput(req, req.Model)
	lastOn := inOn.Messages[len(inOn.Messages)-1]
	resOn, ok := lastOn.Content[0].(*brtypes.ContentBlockMemberToolResult)
	if !ok || len(resOn.Value.Content) != 2 {
		t.Fatalf("vision tool result = %+v, want text + image", lastOn.Content)
	}
	if img, isImg := resOn.Value.Content[1].(*brtypes.ToolResultContentBlockMemberImage); !isImg || img.Value.Format != brtypes.ImageFormatPng {
		t.Fatalf("vision tool result image block = %+v, want PNG image", resOn.Value.Content[1])
	}
}
