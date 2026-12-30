package promptcachesim

import (
	"encoding/json"
	"fmt"
	"strings"

	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

type bedrockHTTPRequest struct {
	ToolConfig      *bedrockHTTPToolConfig `json:"toolConfig,omitempty"`
	System          []bedrockHTTPSystemBlk `json:"system,omitempty"`
	Messages        []bedrockHTTPMessage   `json:"messages,omitempty"`
	InferenceConfig *bedrockHTTPInference  `json:"inferenceConfig,omitempty"`
}

type bedrockHTTPInference struct {
	MaxTokens   *int32   `json:"maxTokens,omitempty"`
	Temperature *float32 `json:"temperature,omitempty"`
}

type bedrockHTTPToolConfig struct {
	Tools []bedrockHTTPTool `json:"tools,omitempty"`
}

type bedrockHTTPTool struct {
	ToolSpec   *bedrockHTTPToolSpec `json:"toolSpec,omitempty"`
	CachePoint *bedrockHTTPCachePt  `json:"cachePoint,omitempty"`
}

type bedrockHTTPToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

type bedrockHTTPSystemBlk struct {
	Text       *string             `json:"text,omitempty"`
	CachePoint *bedrockHTTPCachePt `json:"cachePoint,omitempty"`
}

type bedrockHTTPMessage struct {
	Role    string                  `json:"role"`
	Content []bedrockHTTPContentBlk `json:"content,omitempty"`
}

type bedrockHTTPContentBlk struct {
	Text       *string             `json:"text,omitempty"`
	Image      json.RawMessage     `json:"image,omitempty"`
	ToolUse    *bedrockHTTPToolUse `json:"toolUse,omitempty"`
	ToolResult *bedrockHTTPToolRes `json:"toolResult,omitempty"`
	CachePoint *bedrockHTTPCachePt `json:"cachePoint,omitempty"`
}

type bedrockHTTPToolUse struct {
	ToolUseID string          `json:"toolUseId"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input,omitempty"`
}

type bedrockHTTPToolRes struct {
	ToolUseID string `json:"toolUseId"`
	Content   []struct {
		Text  *string         `json:"text,omitempty"`
		Image json.RawMessage `json:"image,omitempty"`
		JSON  json.RawMessage `json:"json,omitempty"`
	} `json:"content,omitempty"`
}

type bedrockHTTPCachePt struct {
	Type string  `json:"type"`
	TTL  *string `json:"ttl,omitempty"`
}

// ParseBedrockConverseJSON parses a final AWS SDK-serialized Bedrock Converse
// HTTP JSON body in prefix order (toolConfig -> system -> messages), preserving
// full tool inputSchema and exact wire cachePoint / ttl spelling.
func ParseBedrockConverseJSON(rawJSON []byte, profile ResolvedProfile, counter UnitCounter, opts ParseOptions) (*ParsedRequest, error) {
	var wire bedrockHTTPRequest
	if err := json.Unmarshal(rawJSON, &wire); err != nil {
		return nil, fmt.Errorf("parse bedrock converse HTTP JSON: %w", err)
	}
	var temp *float32
	if wire.InferenceConfig != nil {
		temp = wire.InferenceConfig.Temperature
	}
	ctrl, _ := json.Marshal(struct {
		Model       string   `json:"model"`
		Temperature *float32 `json:"temperature,omitempty"`
	}{profile.Model, temp})
	parsed := &ParsedRequest{
		Grammar:        GrammarBedrockConverse,
		Model:          profile.Model,
		ControlsDigest: sha256Hex(ctrl),
	}

	if wire.ToolConfig != nil {
		for _, tool := range wire.ToolConfig.Tools {
			switch {
			case tool.ToolSpec != nil:
				canonical, _ := json.Marshal(tool.ToolSpec)
				toks, err := counter.Count(string(canonical))
				if err != nil {
					return nil, fmt.Errorf("count bedrock wire tool %q: %w", tool.ToolSpec.Name, err)
				}
				parsed.TotalTokens += toks
				parsed.Positions = append(parsed.Positions, WirePosition{
					Section:        LocationTools,
					BlockType:      "tool_spec",
					ContentHash:    sha256Hex(canonical),
					Tokens:         toks,
					LegalForMarker: profile.AllowsLocation(LocationTools),
				})
			case tool.CachePoint != nil:
				attachBedrockHTTPCachePoint(parsed, profile, LocationTools, tool.CachePoint)
			}
		}
	}

	for _, blk := range wire.System {
		switch {
		case blk.Text != nil:
			toks, err := counter.Count(*blk.Text)
			if err != nil {
				return nil, fmt.Errorf("count bedrock wire system text: %w", err)
			}
			parsed.TotalTokens += toks
			parsed.Positions = append(parsed.Positions, WirePosition{
				Section:        LocationSystem,
				BlockType:      "text",
				ContentHash:    sha256Hex([]byte("system:text:" + *blk.Text)),
				Tokens:         toks,
				LegalForMarker: profile.AllowsLocation(LocationSystem),
			})
		case blk.CachePoint != nil:
			attachBedrockHTTPCachePoint(parsed, profile, LocationSystem, blk.CachePoint)
		}
	}

	for _, msg := range wire.Messages {
		for _, blk := range msg.Content {
			switch {
			case blk.Text != nil:
				toks, err := counter.Count(*blk.Text)
				if err != nil {
					return nil, fmt.Errorf("count bedrock wire message text: %w", err)
				}
				parsed.TotalTokens += toks
				parsed.Positions = append(parsed.Positions, WirePosition{
					Section:        LocationMessages,
					BlockType:      "text",
					ContentHash:    sha256Hex([]byte(msg.Role + ":text:" + *blk.Text)),
					Tokens:         toks,
					LegalForMarker: profile.AllowsLocation(LocationMessages),
				})
			case blk.Image != nil:
				toks, err := counter.Count(string(blk.Image))
				if err != nil {
					return nil, fmt.Errorf("count bedrock wire message image: %w", err)
				}
				parsed.TotalTokens += toks
				parsed.Positions = append(parsed.Positions, WirePosition{
					Section:        LocationMessages,
					BlockType:      "image",
					ContentHash:    sha256Hex([]byte(msg.Role + ":image:" + string(blk.Image))),
					Tokens:         toks,
					LegalForMarker: profile.AllowsLocation(LocationMessages),
				})
			case blk.ToolUse != nil:
				canonical, _ := json.Marshal(blk.ToolUse)
				toks, err := counter.Count(string(canonical))
				if err != nil {
					return nil, fmt.Errorf("count bedrock wire toolUse: %w", err)
				}
				parsed.TotalTokens += toks
				parsed.Positions = append(parsed.Positions, WirePosition{
					Section:        LocationMessages,
					BlockType:      "tool_use",
					CollapsedKind:  "tool_use",
					ContentHash:    sha256Hex([]byte(msg.Role + ":tool_use:" + string(canonical))),
					Tokens:         toks,
					LegalForMarker: profile.AllowsLocation(LocationMessages),
				})
			case blk.ToolResult != nil:
				var sb strings.Builder
				for _, p := range blk.ToolResult.Content {
					switch {
					case p.Text != nil:
						sb.WriteString(*p.Text)
					case p.Image != nil:
						sb.WriteString("\x00image:")
						sb.Write(p.Image)
					case p.JSON != nil:
						sb.WriteString("\x00json:")
						sb.Write(p.JSON)
					default:
						return nil, fmt.Errorf("unsupported bedrock wire toolResult content block")
					}
				}
				toks, err := counter.Count(sb.String())
				if err != nil {
					return nil, fmt.Errorf("count bedrock wire toolResult: %w", err)
				}
				parsed.TotalTokens += toks
				parsed.Positions = append(parsed.Positions, WirePosition{
					Section:        LocationMessages,
					BlockType:      "tool_result",
					CollapsedKind:  "tool_result",
					ContentHash:    sha256Hex([]byte(msg.Role + ":tool_result:" + blk.ToolResult.ToolUseID + ":" + sb.String())),
					Tokens:         toks,
					LegalForMarker: profile.AllowsLocation(LocationMessages),
				})
			case blk.CachePoint != nil:
				attachBedrockHTTPCachePoint(parsed, profile, LocationMessages, blk.CachePoint)
			default:
				return nil, fmt.Errorf("unsupported bedrock wire message content block")
			}
		}
	}

	applyVolatileTail(parsed, opts)
	assignCollapsedIndices(parsed.Positions, profile.CollapseLikeToolRuns)
	validateSlotAndTTLOrder(parsed, profile, false)
	return parsed, nil
}

func attachBedrockHTTPCachePoint(parsed *ParsedRequest, profile ResolvedProfile, loc MarkerLocation, cp *bedrockHTTPCachePt) {
	if profile.TTL.BareCheckpointOnly && cp.TTL != nil {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "explicit_ttl_rejected",
			Message:  fmt.Sprintf("model %q requires bare cachePoint without wire ttl field (got %q)", profile.Model, *cp.TTL),
			Position: len(parsed.Positions) - 1,
			Blocking: true,
		})
		return
	}
	var ttl string
	if cp.TTL != nil {
		ttl = *cp.TTL
	}
	attachBedrockCachePoint(parsed, profile, loc, brtypes.CachePointBlock{
		Type: brtypes.CachePointType(cp.Type),
		Ttl:  brtypes.CacheTTL(ttl),
	})
}
