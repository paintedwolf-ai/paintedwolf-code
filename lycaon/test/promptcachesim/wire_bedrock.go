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
// (ToolConfig -> System -> Messages) and validates Bedrock Claude and Nova
// checkpoint semantics independently.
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

	// 1. ToolConfig section.
	if input.ToolConfig != nil {
		if err := parseBedrockTools(parsed, input.ToolConfig.Tools, profile, counter); err != nil {
			return nil, err
		}
	}

	// 2. System section.
	if err := parseBedrockSystem(parsed, input.System, profile, counter); err != nil {
		return nil, err
	}

	// 3. Messages section.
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
			name := aws.ToString(v.Value.Name)
			desc := aws.ToString(v.Value.Description)
			canonical, _ := json.Marshal(struct {
				Name        string `json:"name"`
				Description string `json:"description,omitempty"`
			}{name, desc})
			toks, err := counter.Count(string(canonical))
			if err != nil {
				return fmt.Errorf("count bedrock tool %q: %w", name, err)
			}
			parsed.TotalTokens += toks
			parsed.Positions = append(parsed.Positions, WirePosition{
				Section:        LocationTools,
				BlockType:      "tool_spec",
				ContentHash:    sha256Hex(canonical),
				Tokens:         toks,
				LegalForMarker: profile.AllowsLocation(LocationTools),
			})
		case *brtypes.ToolMemberCachePoint:
			attachBedrockCachePoint(parsed, profile, LocationTools, v.Value)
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
				Tokens:         toks,
				LegalForMarker: profile.AllowsLocation(LocationSystem),
			})
		case *brtypes.SystemContentBlockMemberCachePoint:
			attachBedrockCachePoint(parsed, profile, LocationSystem, v.Value)
		}
	}
	return nil
}

func parseBedrockMessages(parsed *ParsedRequest, msgs []brtypes.Message, profile ResolvedProfile, counter UnitCounter) error {
	for _, msg := range msgs {
		role := string(msg.Role)
		for _, blk := range msg.Content {
			switch v := blk.(type) {
			case *brtypes.ContentBlockMemberText:
				toks, err := counter.Count(v.Value)
				if err != nil {
					return fmt.Errorf("count bedrock message text: %w", err)
				}
				parsed.TotalTokens += toks
				parsed.Positions = append(parsed.Positions, WirePosition{
					Section:        LocationMessages,
					BlockType:      "text",
					ContentHash:    sha256Hex([]byte(role + ":text:" + v.Value)),
					Tokens:         toks,
					LegalForMarker: profile.AllowsLocation(LocationMessages),
				})
			case *brtypes.ContentBlockMemberToolUse:
				text := aws.ToString(v.Value.Name) + ":" + aws.ToString(v.Value.ToolUseId)
				toks, err := counter.Count(text)
				if err != nil {
					return fmt.Errorf("count bedrock tool_use: %w", err)
				}
				parsed.TotalTokens += toks
				parsed.Positions = append(parsed.Positions, WirePosition{
					Section:        LocationMessages,
					BlockType:      "tool_use",
					CollapsedKind:  "tool_use",
					ContentHash:    sha256Hex([]byte(role + ":tool_use:" + text)),
					Tokens:         toks,
					LegalForMarker: profile.AllowsLocation(LocationMessages),
				})
			case *brtypes.ContentBlockMemberToolResult:
				var sb strings.Builder
				for _, part := range v.Value.Content {
					if tp, ok := part.(*brtypes.ToolResultContentBlockMemberText); ok {
						sb.WriteString(tp.Value)
					}
				}
				toks, err := counter.Count(sb.String())
				if err != nil {
					return fmt.Errorf("count bedrock tool_result: %w", err)
				}
				parsed.TotalTokens += toks
				parsed.Positions = append(parsed.Positions, WirePosition{
					Section:        LocationMessages,
					BlockType:      "tool_result",
					CollapsedKind:  "tool_result",
					ContentHash:    sha256Hex([]byte(role + ":tool_result:" + aws.ToString(v.Value.ToolUseId) + ":" + sb.String())),
					Tokens:         toks,
					LegalForMarker: profile.AllowsLocation(LocationMessages),
				})
			case *brtypes.ContentBlockMemberCachePoint:
				attachBedrockCachePoint(parsed, profile, LocationMessages, v.Value)
			}
		}
	}
	return nil
}

func attachBedrockCachePoint(parsed *ParsedRequest, profile ResolvedProfile, loc MarkerLocation, cp brtypes.CachePointBlock) {
	if !profile.AllowsLocation(loc) {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "illegal_marker_location",
			Message:  fmt.Sprintf("cachePoint is not supported in %s for model %q", loc, profile.Model),
			Position: len(parsed.Positions) - 1,
			Blocking: true,
		})
		return
	}
	if len(parsed.Positions) == 0 {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "empty_checkpoint",
			Message:  "cachePoint has no preceding content",
			Position: -1,
			Blocking: true,
		})
		return
	}
	idx := len(parsed.Positions) - 1
	if parsed.Positions[idx].Marker != nil {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code:     "duplicate_marker",
			Message:  fmt.Sprintf("duplicate cachePoint at position %d", idx),
			Position: idx,
			Blocking: true,
		})
		return
	}
	rawTTL := strings.TrimSpace(string(cp.Ttl))
	explicit := rawTTL != ""
	var ttl time.Duration
	if profile.TTL.BareCheckpointOnly {
		if explicit {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code:     "explicit_ttl_rejected",
				Message:  fmt.Sprintf("model %q requires bare cachePoint without ttl (got %q)", profile.Model, rawTTL),
				Position: idx,
				Blocking: true,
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
					Code:     "invalid_ttl",
					Message:  fmt.Sprintf("unsupported Bedrock cachePoint ttl %q for model %q", rawTTL, profile.Model),
					Position: idx,
					Blocking: true,
				})
				return
			}
			ttl = parsedTTL
		}
	}
	marker := WireMarker{
		TTL:           ttl,
		ExplicitTTL:   explicit,
		Kind:          "cache_point",
		Location:      loc,
		PositionIndex: idx,
	}
	parsed.Positions[idx].Marker = &marker
	parsed.Markers = append(parsed.Markers, marker)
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
