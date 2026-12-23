package promptcachesim

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

func marshalBedrockToolSchema(schema brtypes.ToolInputSchema) (json.RawMessage, error) {
	if schema == nil {
		return nil, nil
	}
	switch s := schema.(type) {
	case *brtypes.ToolInputSchemaMemberJson:
		return marshalSmithyDoc(s.Value)
	default:
		return nil, fmt.Errorf("unsupported bedrock tool input schema %T", schema)
	}
}

func marshalSmithyDoc(doc document.Interface) (json.RawMessage, error) {
	if doc == nil {
		return nil, nil
	}
	raw, err := doc.MarshalSmithyDocument()
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var canonical any
	if err := dec.Decode(&canonical); err != nil {
		return nil, err
	}
	out, err := json.Marshal(canonical)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out), nil
}

func marshalBedrockImage(scope string, img brtypes.ImageBlock) (json.RawMessage, error) {
	var srcDigest string
	switch s := img.Source.(type) {
	case *brtypes.ImageSourceMemberBytes:
		srcDigest = "bytes:" + sha256Hex(s.Value)
	case *brtypes.ImageSourceMemberS3Location:
		srcDigest = "s3:" + aws.ToString(s.Value.Uri) + ":" + aws.ToString(s.Value.BucketOwner)
	default:
		return nil, fmt.Errorf("unsupported bedrock image source %T", img.Source)
	}
	raw, _ := json.Marshal(struct {
		Scope  string `json:"scope"`
		Format string `json:"format"`
		Source string `json:"source"`
	}{scope, string(img.Format), srcDigest})
	return json.RawMessage(raw), nil
}

func marshalBedrockDocument(scope string, doc brtypes.DocumentBlock) (json.RawMessage, error) {
	var srcDigest string
	switch s := doc.Source.(type) {
	case *brtypes.DocumentSourceMemberBytes:
		srcDigest = "bytes:" + sha256Hex(s.Value)
	case *brtypes.DocumentSourceMemberS3Location:
		srcDigest = "s3:" + aws.ToString(s.Value.Uri) + ":" + aws.ToString(s.Value.BucketOwner)
	default:
		return nil, fmt.Errorf("unsupported bedrock document source %T", doc.Source)
	}
	raw, _ := json.Marshal(struct {
		Scope  string `json:"scope"`
		Format string `json:"format"`
		Name   string `json:"name,omitempty"`
		Source string `json:"source"`
	}{scope, string(doc.Format), aws.ToString(doc.Name), srcDigest})
	return json.RawMessage(raw), nil
}

func bedrockControlsDigest(input *bedrockruntime.ConverseInput, model string) string {
	var temp *float32
	if input.InferenceConfig != nil {
		temp = input.InferenceConfig.Temperature
	}
	raw, _ := json.Marshal(struct {
		Model       string   `json:"model"`
		Temperature *float32 `json:"temperature,omitempty"`
	}{model, temp})
	return sha256Hex(raw)
}

func parseBedrockToolResult(role string, tr brtypes.ToolResultBlock, profile ResolvedProfile, counter UnitCounter) (WirePosition, error) {
	parts := make([]json.RawMessage, 0, len(tr.Content))
	for _, part := range tr.Content {
		switch p := part.(type) {
		case *brtypes.ToolResultContentBlockMemberText:
			b, _ := json.Marshal(struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}{"text", p.Value})
			parts = append(parts, b)
		case *brtypes.ToolResultContentBlockMemberJson:
			docJSON, err := marshalSmithyDoc(p.Value)
			if err != nil {
				return WirePosition{}, fmt.Errorf("marshal bedrock tool_result json: %w", err)
			}
			b, _ := json.Marshal(struct {
				Type string          `json:"type"`
				JSON json.RawMessage `json:"json"`
			}{"json", docJSON})
			parts = append(parts, b)
		case *brtypes.ToolResultContentBlockMemberImage:
			b, err := marshalBedrockImage("tool_result", p.Value)
			if err != nil {
				return WirePosition{}, err
			}
			parts = append(parts, b)
		case *brtypes.ToolResultContentBlockMemberDocument:
			b, err := marshalBedrockDocument("tool_result", p.Value)
			if err != nil {
				return WirePosition{}, err
			}
			parts = append(parts, b)
		default:
			return WirePosition{}, fmt.Errorf("unsupported bedrock tool_result content block %T", part)
		}
	}
	canonical, _ := json.Marshal(struct {
		Role      string            `json:"role"`
		ToolUseID string            `json:"tool_use_id"`
		Status    string            `json:"status,omitempty"`
		Content   []json.RawMessage `json:"content"`
	}{role, aws.ToString(tr.ToolUseId), string(tr.Status), parts})
	toks, err := counter.Count(string(canonical))
	if err != nil {
		return WirePosition{}, fmt.Errorf("count bedrock tool_result: %w", err)
	}
	return WirePosition{
		Section: LocationMessages, BlockType: "tool_result", CollapsedKind: "tool_result",
		ContentHash: sha256Hex(canonical), RawText: string(canonical),
		Tokens: toks, LegalForMarker: profile.AllowsLocation(LocationMessages),
	}, nil
}

func parseBedrockReasoning(role string, rc brtypes.ReasoningContentBlock, profile ResolvedProfile, counter UnitCounter) (WirePosition, error) {
	var canonical []byte
	var btype string
	switch r := rc.(type) {
	case *brtypes.ReasoningContentBlockMemberReasoningText:
		btype = "thinking"
		canonical, _ = json.Marshal(struct {
			Role      string `json:"role"`
			Text      string `json:"text"`
			Signature string `json:"signature,omitempty"`
		}{role, aws.ToString(r.Value.Text), aws.ToString(r.Value.Signature)})
	case *brtypes.ReasoningContentBlockMemberRedactedContent:
		btype = "redacted_thinking"
		canonical, _ = json.Marshal(struct {
			Role   string `json:"role"`
			Digest string `json:"redacted_sha256"`
		}{role, sha256Hex(r.Value)})
	default:
		return WirePosition{}, fmt.Errorf("unsupported bedrock reasoning block %T", rc)
	}
	toks, err := counter.Count(string(canonical))
	if err != nil {
		return WirePosition{}, fmt.Errorf("count bedrock reasoning: %w", err)
	}
	legal := profile.AllowsLocation(LocationMessages) && !profile.DisallowThinkingMarker
	return WirePosition{
		Section: LocationMessages, BlockType: btype,
		ContentHash: sha256Hex(canonical), RawText: string(canonical),
		Tokens: toks, LegalForMarker: legal,
	}, nil
}
