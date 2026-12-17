package bedrock

import (
	"encoding/base64"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/document"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

type bedrockBlockOrigin struct {
	Role        string
	MsgIndex    int
	BlockIndex  int
	SourceIndex int
}

// ProjectMessages projects host messages onto Converse. Only the preamble
// becomes standing system content; later system rows are user text so host
// state stays in conversation order. Each checkpoint follows the last block
// its marked row emits, or the system prompt when the row is part of it.
func ProjectMessages(msgs []api.Message, checkpoints []providerwire.PromptCacheBreakpoint, vision bool, sessionID string) (system []brtypes.SystemContentBlock, out []brtypes.Message) {
	system, out, _, _ = projectMessagesWithOrigins(msgs, checkpoints, vision, sessionID)
	return system, out
}

func projectMessagesWithOrigins(msgs []api.Message, checkpoints []providerwire.PromptCacheBreakpoint, vision bool, sessionID string) (system []brtypes.SystemContentBlock, out []brtypes.Message, sysOrigins []int, msgOrigins []bedrockBlockOrigin) {
	var sys strings.Builder
	preambleEnd := providerwire.SystemPreambleEnd(msgs)
	pendingToolUseIDs := make(providerwire.ToolCallPairs)
	// Track non-cachePoint block counts per wire message so BlockIndex matches
	// extractNormalizedMessageBlocks after cachePoint stripping.
	var nonCacheBlocks []int

	add := func(role brtypes.ConversationRole, block brtypes.ContentBlock, srcIdx int) {
		if n := len(out); n > 0 && out[n-1].Role == role {
			msgIdx := n - 1
			blockIdx := nonCacheBlocks[msgIdx]
			nonCacheBlocks[msgIdx]++
			out[msgIdx].Content = append(out[msgIdx].Content, block)
			msgOrigins = append(msgOrigins, bedrockBlockOrigin{Role: string(role), MsgIndex: msgIdx, BlockIndex: blockIdx, SourceIndex: srcIdx})
			return
		}
		msgIdx := len(out)
		out = append(out, brtypes.Message{Role: role, Content: []brtypes.ContentBlock{block}})
		nonCacheBlocks = append(nonCacheBlocks, 1)
		msgOrigins = append(msgOrigins, bedrockBlockOrigin{Role: string(role), MsgIndex: msgIdx, BlockIndex: 0, SourceIndex: srcIdx})
	}

	for i, m := range msgs {
		switch m.Role {
		case api.MessageRoleSystem:
			if strings.TrimSpace(m.Content) == "" {
				continue
			}
			if i >= preambleEnd {
				add(brtypes.ConversationRoleUser, &brtypes.ContentBlockMemberText{Value: m.Content}, i)
				continue
			}
			if sys.Len() > 0 {
				sys.WriteString("\n\n")
			}
			sys.WriteString(m.Content)
			sysOrigins = append(sysOrigins, i)
		case api.MessageRoleAssistant:
			if m.Content != "" {
				add(brtypes.ConversationRoleAssistant, &brtypes.ContentBlockMemberText{Value: m.Content}, i)
			}
			if len(m.ToolCalls) > 0 {
				clear(pendingToolUseIDs)
				for _, tc := range m.ToolCalls {
					id := pendingToolUseIDs.Add(tc, true)
					add(brtypes.ConversationRoleAssistant, &brtypes.ContentBlockMemberToolUse{
						Value: brtypes.ToolUseBlock{
							ToolUseId: aws.String(id),
							Name:      aws.String(tc.Name),
							Input:     document.NewLazyDocument(providerwire.ToolArgs(tc.Args)),
						},
					}, i)
				}
			}
		case api.MessageRoleTool:
			content := m.Content
			if content == "" && m.ToolResult != nil {
				content = m.ToolResult.Content
			}
			toolUseID, paired := pendingToolUseIDs.Take(m.ToolResult)
			if !paired {
				continue
			}
			result := []brtypes.ToolResultContentBlock{&brtypes.ToolResultContentBlockMemberText{Value: content}}
			if image, ok := bedrockToolResultImage(m); ok {
				result = append(result, &brtypes.ToolResultContentBlockMemberImage{Value: image})
			}
			add(brtypes.ConversationRoleUser, &brtypes.ContentBlockMemberToolResult{
				Value: brtypes.ToolResultBlock{ToolUseId: aws.String(toolUseID), Content: result},
			}, i)
		default:
			if m.Content != "" {
				add(brtypes.ConversationRoleUser, &brtypes.ContentBlockMemberText{Value: m.Content}, i)
			}
			if vision {
				for _, artifactID := range m.ArtifactIDs {
					mime, encoded, ok := providerwire.UserArtifactWireImage(sessionID, artifactID)
					if !ok {
						continue
					}
					data, err := base64.StdEncoding.DecodeString(encoded)
					if err != nil {
						continue
					}
					format, ok := bedrockImageFormat(mime)
					if !ok {
						continue
					}
					add(brtypes.ConversationRoleUser, &brtypes.ContentBlockMemberImage{Value: brtypes.ImageBlock{
						Format: format, Source: &brtypes.ImageSourceMemberBytes{Value: data},
					}}, i)
				}
			}
		}
	}
	if sys.Len() > 0 {
		system = []brtypes.SystemContentBlock{&brtypes.SystemContentBlockMemberText{Value: sys.String()}}
	}
	system, out = applyBedrockCheckpoints(system, out, sysOrigins, msgOrigins, checkpoints)
	return system, out, sysOrigins, msgOrigins
}

func bedrockProjectedWirePositions(system []brtypes.SystemContentBlock, messages []brtypes.Message, sysOrigins []int, msgOrigins []bedrockBlockOrigin) []providerwire.ProjectedWirePosition {
	out := make([]providerwire.ProjectedWirePosition, 0, len(system)+len(msgOrigins))
	if len(system) > 0 {
		srcIdx := -1
		if len(sysOrigins) > 0 {
			srcIdx = sysOrigins[len(sysOrigins)-1]
		}
		out = append(out, providerwire.ProjectedWirePosition{
			SourceIndex: srcIdx,
			Section:     "system",
			Markable:    true,
		})
	}
	for _, o := range msgOrigins {
		if o.MsgIndex < 0 || o.MsgIndex >= len(messages) {
			continue
		}
		blocks := messages[o.MsgIndex].Content
		if o.BlockIndex < 0 || o.BlockIndex >= len(blocks) {
			continue
		}
		collapsed := ""
		markable := true
		switch blocks[o.BlockIndex].(type) {
		case *brtypes.ContentBlockMemberToolUse:
			collapsed = "tool_use"
		case *brtypes.ContentBlockMemberToolResult:
			collapsed = "tool_result"
		case *brtypes.ContentBlockMemberReasoningContent:
			markable = false
		}
		out = append(out, providerwire.ProjectedWirePosition{
			SourceIndex:   o.SourceIndex,
			Section:       "messages",
			CollapsedKind: collapsed,
			Markable:      markable,
		})
	}
	return out
}

type bedrockBlockKey struct{ msgIdx, blockIdx int }

// resolveBedrockCheckpoints finds the block each checkpoint follows: the last
// block emitted by its row or an earlier one, else the system prompt. The
// first checkpoint resolved to a block keeps it.
func resolveBedrockCheckpoints(hasSystem bool, sysOrigins []int, msgOrigins []bedrockBlockOrigin, checkpoints []providerwire.PromptCacheBreakpoint) (map[bedrockBlockKey]providerwire.PromptCacheBreakpoint, *providerwire.PromptCacheBreakpoint) {
	afterBlock := make(map[bedrockBlockKey]providerwire.PromptCacheBreakpoint, len(checkpoints))
	var systemCheckpoint *providerwire.PromptCacheBreakpoint
	for i := range checkpoints {
		bp := checkpoints[i]
		foundMsg := false
		for j := len(msgOrigins) - 1; j >= 0; j-- {
			o := msgOrigins[j]
			if o.SourceIndex <= bp.Index {
				key := bedrockBlockKey{msgIdx: o.MsgIndex, blockIdx: o.BlockIndex}
				if _, exists := afterBlock[key]; !exists {
					afterBlock[key] = bp
				}
				foundMsg = true
				break
			}
		}
		if !foundMsg && hasSystem && len(sysOrigins) > 0 && sysOrigins[0] <= bp.Index {
			bpCopy := bp
			systemCheckpoint = &bpCopy
		}
	}
	return afterBlock, systemCheckpoint
}

func applyBedrockCheckpoints(system []brtypes.SystemContentBlock, out []brtypes.Message, sysOrigins []int, msgOrigins []bedrockBlockOrigin, checkpoints []providerwire.PromptCacheBreakpoint) ([]brtypes.SystemContentBlock, []brtypes.Message) {
	if len(checkpoints) == 0 {
		return system, out
	}
	afterBlock, systemCheckpoint := resolveBedrockCheckpoints(len(system) > 0, sysOrigins, msgOrigins, checkpoints)
	if len(afterBlock) > 0 {
		for m := range out {
			orig := out[m].Content
			rebuilt := make([]brtypes.ContentBlock, 0, len(orig)+len(afterBlock))
			for b, blk := range orig {
				rebuilt = append(rebuilt, blk)
				if bp, ok := afterBlock[bedrockBlockKey{msgIdx: m, blockIdx: b}]; ok {
					rebuilt = append(rebuilt, &brtypes.ContentBlockMemberCachePoint{Value: cachePoint(bp)})
				}
			}
			out[m].Content = rebuilt
		}
	}
	if systemCheckpoint != nil && len(system) > 0 {
		system = append(system, &brtypes.SystemContentBlockMemberCachePoint{Value: cachePoint(*systemCheckpoint)})
	}
	return system, out
}

// cachePoint is one checkpoint with the lifetime its boundary takes.
func cachePoint(bp providerwire.PromptCacheBreakpoint) brtypes.CachePointBlock {
	return brtypes.CachePointBlock{Type: brtypes.CachePointTypeDefault, Ttl: brtypes.CacheTTL(providerwire.LifetimeToken(bp.Lifetime))}
}

// bedrockToolResultImage converts the image a prepared tool result attaches.
func bedrockToolResultImage(m api.Message) (brtypes.ImageBlock, bool) {
	image, ok := providerwire.ToolResultImage(m)
	if !ok {
		return brtypes.ImageBlock{}, false
	}
	format, ok := bedrockImageFormat(image.Mime)
	if !ok {
		return brtypes.ImageBlock{}, false
	}
	data, err := base64.StdEncoding.DecodeString(image.Base64)
	if err != nil {
		return brtypes.ImageBlock{}, false
	}
	return brtypes.ImageBlock{Format: format, Source: &brtypes.ImageSourceMemberBytes{Value: data}}, true
}

func bedrockImageFormat(mime string) (brtypes.ImageFormat, bool) {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/png":
		return brtypes.ImageFormatPng, true
	case "image/jpeg":
		return brtypes.ImageFormatJpeg, true
	case "image/gif":
		return brtypes.ImageFormatGif, true
	case "image/webp":
		return brtypes.ImageFormatWebp, true
	default:
		return "", false
	}
}

// mapConverseOutput projects a Converse response onto a Completion.
func mapConverseOutput(out *bedrockruntime.ConverseOutput) *modelcall.Completion {
	if out == nil {
		return &modelcall.Completion{}
	}
	completion := &modelcall.Completion{Usage: bedrockUsage(out.Usage)}
	msg, ok := out.Output.(*brtypes.ConverseOutputMemberMessage)
	if !ok {
		return completion
	}
	var content strings.Builder
	for _, block := range msg.Value.Content {
		switch b := block.(type) {
		case *brtypes.ContentBlockMemberText:
			content.WriteString(b.Value)
		case *brtypes.ContentBlockMemberToolUse:
			completion.ToolCalls = append(completion.ToolCalls, api.ToolCall{
				ID:     providerwire.NewToolCallID(),
				WireID: aws.ToString(b.Value.ToolUseId),
				Name:   aws.ToString(b.Value.Name),
				Args:   documentToMap(b.Value.Input),
			})
		}
	}
	completion.Content = content.String()
	return completion
}

func bedrockUsage(u *brtypes.TokenUsage) modelcall.TokenUsage {
	if u == nil {
		return modelcall.TokenUsage{}
	}
	cacheRead := int(aws.ToInt32(u.CacheReadInputTokens))
	cacheWrite := int(aws.ToInt32(u.CacheWriteInputTokens))
	var cacheWrite1H int
	for _, detail := range u.CacheDetails {
		if detail.Ttl == brtypes.CacheTTLOneHour {
			cacheWrite1H += int(aws.ToInt32(detail.InputTokens))
		}
	}
	return modelcall.TokenUsage{
		Present:                    u.InputTokens != nil || u.OutputTokens != nil,
		Incomplete:                 u.InputTokens == nil || u.OutputTokens == nil,
		PromptTokens:               int(aws.ToInt32(u.InputTokens)) + cacheRead + cacheWrite,
		CompletionTokens:           int(aws.ToInt32(u.OutputTokens)),
		CacheReadInputTokens:       cacheRead,
		CacheCreationInputTokens:   cacheWrite,
		CacheCreation1HInputTokens: cacheWrite1H,
	}
}

func documentToMap(doc document.Interface) map[string]any {
	if doc == nil {
		return nil
	}
	var m map[string]any
	if err := doc.UnmarshalSmithyDocument(&m); err != nil {
		return nil
	}
	return m
}
