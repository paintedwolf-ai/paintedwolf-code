package discovery

import (
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/pkg/api"
)

func ollamaThinking(capabilities []string, model string) *modelinfo.ThinkingCapabilities {
	switch ListAnyEvidence(capabilities, "thinking") {
	case modelinfo.CapabilityUnsupported:
		return &modelinfo.ThinkingCapabilities{State: api.ThinkingCapabilityStateUnsupported}
	case modelinfo.CapabilitySupported:
		// Family declarations describe controls the native inventory does not list.
		if rule, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, model); ok && rule.Controls != nil {
			return rule.Controls.Clone()
		}
		return &modelinfo.ThinkingCapabilities{State: api.ThinkingCapabilityStateSupported, CanEnable: true, CanDisable: true}
	default:
		return nil
	}
}
