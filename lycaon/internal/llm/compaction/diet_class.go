package compaction

import (
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	DietEligibilityHot      = "hot"
	DietEligibilityPinned   = "pinned"
	DietEligibilityEligible = "eligible"
	boundedReadTokenCeiling = readcaps.LineLimit * 20
)

// DietStampPreserveStructure is the host override for structure-preserving compact.
const DietStampPreserveStructure = string(evidence.TranscriptDietPreserveStructure)

// MessageDietClass is the single gate result for transcript diet routing.
type MessageDietClass struct {
	Eligibility string
	Strategy    evidence.TranscriptDiet
}

// ClassifyMessageDietInput is the machine-state input for ClassifyMessageDiet.
type ClassifyMessageDietInput struct {
	Index    int
	Messages []ContextMessage
	Binding  *evidence.Binding
	// ForceEligible skips hot (commit-time wire compact).
	ForceEligible bool
}

// ClassifyMessageDiet applies diet eligibility then strategy.
// Hot covers current-turn tool rows and undecided live host kicks.
func ClassifyMessageDiet(in ClassifyMessageDietInput) MessageDietClass {
	if in.Index < 0 || in.Index >= len(in.Messages) {
		return MessageDietClass{Eligibility: DietEligibilityEligible, Strategy: evidence.TranscriptDietAgeDefault}
	}
	msg := in.Messages[in.Index]
	if msg.ContextPinned || msg.ModelReasoning != nil || msg.CompactionCheckpoint || messageview.IsCompactionSummary(msg.ContentParts) || isWorkerCard(msg) {
		return MessageDietClass{Eligibility: DietEligibilityPinned}
	}
	if !in.ForceEligible {
		if api.MessageRole(msg.Role) == api.MessageRoleTool && in.Index > lastAssistantIndex(in.Messages) {
			return MessageDietClass{Eligibility: DietEligibilityHot, Strategy: evidence.TranscriptDietAgeDefault}
		}
		if isLiveHostKick(msg) && in.Index > liveHostKickBoundary(in.Messages) {
			return MessageDietClass{Eligibility: DietEligibilityHot, Strategy: evidence.TranscriptDietAgeDefault}
		}
	}
	return MessageDietClass{Eligibility: DietEligibilityEligible, Strategy: resolveDietStrategy(msg, in.Binding)}
}

// isWorkerCard holds for the host's card of a worker's round. Its stored text is
// the whole envelope, and only its parts tell the host's words from the worker's.
func isWorkerCard(msg ContextMessage) bool {
	return msg.WorkerSummary != nil && msg.Origin == api.MessageOriginHost && api.MessageRole(msg.Role) == api.MessageRoleUser
}

func isLiveHostKick(msg ContextMessage) bool {
	if msg.Origin != api.MessageOriginHost {
		return false
	}
	if msg.Kind == api.MessageKindHostKick {
		return true
	}
	for _, part := range msg.ContentParts {
		if part.Source == api.ContentSourceKickInstruction || part.Source == api.ContentSourceWorkerResultData {
			return true
		}
	}
	return false
}

func isRetainedOutsideTail(msg ContextMessage, index, kickBoundary int) bool {
	return msg.ContextPinned || (isLiveHostKick(msg) && index > kickBoundary)
}

// liveHostKickBoundary delegates to pkg/api.LastHistoricalKickBoundaryBy so
// compaction and provider projection share one authoritative boundary.
func liveHostKickBoundary(messages []ContextMessage) int {
	return api.LastHistoricalKickBoundaryBy(len(messages), func(i int) api.Message {
		m := messages[i]
		return api.Message{
			Role:                 api.MessageRole(m.Role),
			Kind:                 m.Kind,
			Origin:               m.Origin,
			Visibility:           m.Visibility,
			CompactionCheckpoint: m.CompactionCheckpoint,
		}
	})
}

func lastAssistantIndex(messages []ContextMessage) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if api.MessageRole(messages[i].Role) == api.MessageRoleAssistant {
			return i
		}
	}
	return -1
}

func resolveDietStrategy(msg ContextMessage, binding *evidence.Binding) evidence.TranscriptDiet {
	if diet := msg.Diet; diet != nil && (strings.TrimSpace(diet.Stamp) == DietStampPreserveStructure || diet.Source == api.MessageDietSourceOverlayMerge) {
		return evidence.TranscriptDietPreserveStructure
	}
	if binding == nil {
		binding = evidence.ActiveBinding()
	}
	toolName := strings.TrimSpace(msg.ToolName)
	if toolName == "" {
		return evidence.TranscriptDietAgeDefault
	}
	return binding.TranscriptDietForTool(toolName)
}

// SkipOversizedChunk preserves protected rows and tool-specific size allowances.
func (c MessageDietClass) SkipOversizedChunk(content string) bool {
	if c.Eligibility == DietEligibilityHot || c.Eligibility == DietEligibilityPinned {
		return true
	}
	switch c.Strategy {
	case evidence.TranscriptDietShapeBounded:
		return tokenest.EstimateDefault(content) < boundedReadTokenCeiling
	case evidence.TranscriptDietAnchorResidue:
		return tokenest.EstimateDefault(content) <= summarizePackInlineTokens
	default:
		return false
	}
}
