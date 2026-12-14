package anthropic

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

func withThinkingRules(t *testing.T, rules []modelinfo.ThinkingRule) {
	t.Helper()
	providerprofile.PublishCatalogRules(nil, rules, nil, nil)
	t.Cleanup(func() { providerprofile.PublishCatalogRules(nil, nil, nil, nil) })
}
