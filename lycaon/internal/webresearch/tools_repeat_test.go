package webresearch

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// The duplicate-query code is raised exactly when the search replayed a cached result.
func TestWebSearchRaisesDuplicateQueryFromRepeatFact(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	deps := ToolDeps{Crawler: newTestCrawler(), Discovery: NewDiscovery(newTestCrawler()), FetchBudget: NewFetchBudget(DefaultFetchURLLimits()),
		Registry: NewRegistry(testCatalog(t), nil)}
	factory := func(_ context.Context, _ tools.ToolContext) DirectDiscoverer {
		return &FakeDirectDiscoverer{Hits: []WebHit{{Title: "Doc", URL: "https://example.com/doc", Snippet: "guide", Provider: "direct"}}}
	}
	testutil.FailErr(t, "RegisterToolsWithFactory", RegisterToolsWithFactory(reg, deps, func() DirectDiscovererFactory { return factory }))
	repeats := 0
	for range 2 {
		out := &tools.ToolInvocationOut{}
		raw, err := reg.Run(context.Background(), "web_search", map[string]any{"query": "widget guide"}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess-1"},
			Effects:  tools.InvocationEffects{Out: out},
		})
		testutil.FailErr(t, "web_search", err)
		var result WebSearchResult
		testutil.FailErr(t, "decode result", json.Unmarshal([]byte(raw), &result))
		if result.RepeatSearch {
			repeats++
		}
		if got := out.Facts.HasCode(policycode.WebSearchDuplicateQuery); got != result.RepeatSearch {
			t.Fatalf("duplicate-query raised = %v, result repeat = %v", got, result.RepeatSearch)
		}
	}
	if repeats != 1 {
		t.Fatalf("repeated searches = %d, want the second of two", repeats)
	}
}
