package promptcachesim

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

// ParseBedrockConverseInput parses a Bedrock ConverseInput in prefix order
// (ToolConfig -> System -> Messages), hashing and counting all model-visible
// fields and rejecting unsupported block types explicitly.
func ParseBedrockConverseInput(input *bedrockruntime.ConverseInput, profile ResolvedProfile, counter UnitCounter, opts ParseOptions) (*ParsedRequest, error) {
	if input == nil {
		return nil, fmt.Errorf("bedrock ConverseInput is nil")
	}
	model := aws.ToString(input.ModelId)
	if model == "" {
		model = profile.Model
	}
	parsed := &ParsedRequest{
		Grammar:        GrammarBedrockConverse,
		Model:          model,
		ControlsDigest: bedrockControlsDigest(input, model),
	}

	if input.ToolConfig != nil {
		if err := parseBedrockTools(parsed, input.ToolConfig.Tools, profile, counter); err != nil {
			return nil, err
		}
	}
	if err := parseBedrockSystem(parsed, input.System, profile, counter); err != nil {
		return nil, err
	}
	if err := parseBedrockMessages(parsed, input.Messages, profile, counter); err != nil {
		return nil, err
	}

	applyVolatileTail(parsed, opts)
	assignCollapsedIndices(parsed.Positions, profile.CollapseLikeToolRuns)
	validateSlotAndTTLOrder(parsed, profile, false)
	return parsed, nil
}

func parseBedrockTools(parsed *ParsedRequest, tools []brtypes.Tool, profile ResolvedProfile, counter UnitCounter) error {
	for _, t := range tools {
		switch v := t.(type) {
		case *brtypes.ToolMemberToolSpec:
			schemaJSON, err := marshalBedrockToolSchema(v.Value.InputSchema)
			if err != nil {
				return err
			}
			canonical, err := json.Marshal(struct {
				Name        string          `json:"name"`
				Description string          `json:"description,omitempty"`
				InputSchema json.RawMessage `json:"input_schema,omitempty"`
			}{aws.ToString(v.Value.Name), aws.ToString(v.Value.Description), schemaJSON})
			if err != nil {
				return fmt.Errorf("marshal bedrock tool %q: %w", aws.ToString(v.Value.Name), err)
			}
			toks, err := counter.Count(string(canonical))
			if err != nil {
				return fmt.Errorf("count bedrock tool %q: %w", aws.ToString(v.Value.Name), err)
			}
			parsed.TotalTokens += toks
			parsed.Positions = append(parsed.Positions, WirePosition{
				Section:        LocationTools,
				BlockType:      "tool_spec",
				ContentHash:    sha256Hex(canonical),
				RawText:        string(canonical),
				Tokens:         toks,
				LegalForMarker: profile.AllowsLocation(LocationTools),
			})
		case *brtypes.ToolMemberCachePoint:
			attachBedrockCachePoint(parsed, profile, LocationTools, v.Value)
		default:
			return fmt.Errorf("unsupported bedrock tool block %T", t)
		}
	}
	return nil
}

func parseBedrockSystem(parsed *ParsedRequest, blocks []brtypes.SystemContentBlock, profile ResolvedProfile, counter UnitCounter) error {
	for _, blk := range blocks {
		switch v := blk.(type) {
		case *brtypes.SystemContentBlockMemberText:
			toks, err := counter.Count(v.Value)
			if err != nil {
				return fmt.Errorf("count bedrock system text: %w", err)
			}
			parsed.TotalTokens += toks
			parsed.Positions = append(parsed.Positions, WirePosition{
				Section:        LocationSystem,
				BlockType:      "text",
				ContentHash:    sha256Hex([]byte("system:text:" + v.Value)),
				RawText:        v.Value,
				Tokens:         toks,
				LegalForMarker: profile.AllowsLocation(LocationSystem),
			})
		case *brtypes.SystemContentBlockMemberCachePoint:
			attachBedrockCachePoint(parsed, profile, LocationSystem, v.Value)
		default:
			return fmt.Errorf("unsupported bedrock system block %T", blk)
		}
	}
	return nil
}

func parseBedrockMessages(parsed *ParsedRequest, msgs []brtypes.Message, profile ResolvedProfile, counter UnitCounter) error {
	for _, msg := range msgs {
		role := string(msg.Role)
		for _, blk := range msg.Content {
			if cp, ok := blk.(*brtypes.ContentBlockMemberCachePoint); ok {
				attachBedrockCachePoint(parsed, profile, LocationMessages, cp.Value)
				continue
			}
			pos, err := parseBedrockContentBlock(role, blk, profile, counter)
			if err != nil {
				return err
			}
			parsed.TotalTokens += pos.Tokens
			parsed.Positions = append(parsed.Positions, pos)
		}
	}
	return nil
}

func parseBedrockContentBlock(role string, blk brtypes.ContentBlock, profile ResolvedProfile, counter UnitCounter) (WirePosition, error) {
	switch v := blk.(type) {
	case *brtypes.ContentBlockMemberText:
		toks, err := counter.Count(v.Value)
		if err != nil {
			return WirePosition{}, fmt.Errorf("count bedrock text: %w", err)
		}
		return WirePosition{
			Section: LocationMessages, BlockType: "text",
			ContentHash: sha256Hex([]byte(role + ":text:" + v.Value)), RawText: v.Value,
			Tokens: toks, LegalForMarker: profile.AllowsLocation(LocationMessages),
		}, nil
	case *brtypes.ContentBlockMemberToolUse:
		inputJSON, err := marshalSmithyDoc(v.Value.Input)
		if err != nil {
			return WirePosition{}, fmt.Errorf("marshal bedrock tool_use input: %w", err)
		}
		canonical, _ := json.Marshal(struct {
			Role  string          `json:"role"`
			ID    string          `json:"tool_use_id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input,omitempty"`
		}{role, aws.ToString(v.Value.ToolUseId), aws.ToString(v.Value.Name), inputJSON})
		toks, err := counter.Count(string(canonical))
		if err != nil {
			return WirePosition{}, fmt.Errorf("count bedrock tool_use: %w", err)
		}
		return WirePosition{
			Section: LocationMessages, BlockType: "tool_use", CollapsedKind: "tool_use",
			ContentHash: sha256Hex(canonical), RawText: string(canonical),
			Tokens: toks, LegalForMarker: profile.AllowsLocation(LocationMessages),
		}, nil
	case *brtypes.ContentBlockMemberToolResult:
		return parseBedrockToolResult(role, v.Value, profile, counter)
	case *brtypes.ContentBlockMemberImage:
		canonical, err := marshalBedrockImage(role, v.Value)
		if err != nil {
			return WirePosition{}, err
		}
		toks, err := counter.Count(string(canonical))
		if err != nil {
			return WirePosition{}, fmt.Errorf("count bedrock image: %w", err)
		}
		return WirePosition{
			Section: LocationMessages, BlockType: "image",
			ContentHash: sha256Hex(canonical), RawText: string(canonical),
			Tokens: toks, LegalForMarker: profile.AllowsLocation(LocationMessages),
		}, nil
	case *brtypes.ContentBlockMemberDocument:
		canonical, err := marshalBedrockDocument(role, v.Value)
		if err != nil {
			return WirePosition{}, err
		}
		toks, err := counter.Count(string(canonical))
		if err != nil {
			return WirePosition{}, fmt.Errorf("count bedrock document: %w", err)
		}
		return WirePosition{
			Section: LocationMessages, BlockType: "document",
			ContentHash: sha256Hex(canonical), RawText: string(canonical),
			Tokens: toks, LegalForMarker: profile.AllowsLocation(LocationMessages),
		}, nil
	case *brtypes.ContentBlockMemberReasoningContent:
		return parseBedrockReasoning(role, v.Value, profile, counter)
	default:
		return WirePosition{}, fmt.Errorf("unsupported bedrock message content block %T", blk)
	}
}

func attachBedrockCachePoint(parsed *ParsedRequest, profile ResolvedProfile, loc MarkerLocation, cp brtypes.CachePointBlock) {
	if !profile.AllowsLocation(loc) {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code: "illegal_marker_location", Message: fmt.Sprintf("cachePoint is not supported in %s for model %q", loc, profile.Model),
			Position: len(parsed.Positions) - 1, Blocking: true,
		})
		return
	}
	if len(parsed.Positions) == 0 {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code: "empty_checkpoint", Message: "cachePoint has no preceding content", Position: -1, Blocking: true,
		})
		return
	}
	idx := len(parsed.Positions) - 1
	if parsed.Positions[idx].Marker != nil {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code: "duplicate_marker", Message: fmt.Sprintf("duplicate cachePoint at position %d", idx), Position: idx, Blocking: true,
		})
		return
	}
	rawTTL := strings.TrimSpace(string(cp.Ttl))
	explicit := rawTTL != ""
	var ttl time.Duration
	if profile.TTL.BareCheckpointOnly {
		if explicit {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code: "explicit_ttl_rejected", Message: fmt.Sprintf("model %q requires bare cachePoint without ttl (got %q)", profile.Model, rawTTL),
				Position: idx, Blocking: true,
			})
			return
		}
		ttl = profile.TTL.FixedTTL
	} else {
		ttl = profile.TTL.DefaultTTL
		if explicit {
			parsedTTL, err := parseCacheTTLToken(rawTTL)
			if err != nil || !profile.AllowsTTL(parsedTTL) {
				parsed.Violations = append(parsed.Violations, WireViolation{
					Code: "invalid_ttl", Message: fmt.Sprintf("unsupported Bedrock cachePoint ttl %q for model %q", rawTTL, profile.Model),
					Position: idx, Blocking: true,
				})
				return
			}
			ttl = parsedTTL
		}
	}
	marker := WireMarker{TTL: ttl, ExplicitTTL: explicit, Kind: "cache_point", Location: loc, PositionIndex: idx}
	parsed.Positions[idx].Marker = &marker
	parsed.Markers = append(parsed.Markers, marker)
}
