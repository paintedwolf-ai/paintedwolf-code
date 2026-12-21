package anthropic

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

func withThinkingRules(t *testing.T, rules []modelinfo.ThinkingRule) {
	t.Helper()
	prevCatalog := providerprofile.ActiveCatalogRules()
	providerprofile.PublishCatalogRules(nil, rules, nil, nil)
	t.Cleanup(func() { providerprofile.PublishCatalogSnapshot(prevCatalog) })
}
