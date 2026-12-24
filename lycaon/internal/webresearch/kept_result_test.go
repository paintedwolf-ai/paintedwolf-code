package webresearch

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// However little of a page a reply shows, the page handed over to keep is whole.
func TestFetchHandsOverTheWholePageWhateverTheReplyShows(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	var page strings.Builder
	for i := range 1200 {
		fmt.Fprintf(&page, "line %d of the page\n", i)
	}
	url := testHTTPServer(t, "text/plain", page.String())
	for name, args := range map[string]fetchURLToolArgs{
		"outline": {},
		"range":   {Offset: 3, Limit: 2},
	} {
		t.Run(name, func(t *testing.T) {
			out := &tools.ToolInvocationOut{}
			args.Crawler, args.Budget, args.URL = newTestCrawler(), NewFetchBudget(DefaultFetchURLLimits()), url
			args.Tctx.Effects.Out = out
			_, _, err := fetchURLTool(t.Context(), args)
			testutil.FailErr(t, "fetch", err)
			if out.KeptResult == nil || strings.TrimSpace(out.KeptResult.Text) != strings.TrimSpace(page.String()) {
				t.Fatalf("not the whole page: %+v", out.KeptResult)
			}
			if !slices.Equal(out.KeptResult.Sources, []string{url}) {
				t.Fatalf("sources = %v, want %s", out.KeptResult.Sources, url)
			}
		})
	}
}

func TestSearchHandsOverEveryHitWithItsAddress(t *testing.T) {
	var calls atomic.Int32
	hits := make([]WebHit, 8)
	want := []string{SearchToolName}
	for i := range hits {
		hits[i] = WebHit{Title: "Hit", URL: fmt.Sprintf("https://hits.example.test/%d", i), Snippet: strings.Repeat("words ", 400), Provider: "direct"}
		want = append(want, hits[i].URL)
	}
	reg := tools.NewDefaultRegistry()
	deps := ToolDeps{Crawler: newTestCrawler(), Discovery: NewDiscovery(newTestCrawler()), FetchBudget: NewFetchBudget(DefaultFetchURLLimits())}
	testutil.FailErr(t, "register tools", RegisterToolsWithFactory(reg, deps, func() DirectDiscovererFactory {
		return func(context.Context, tools.ToolContext) DirectDiscoverer {
			return &countingDirectDiscoverer{hits: hits, calls: &calls}
		}
	}))
	out := &tools.ToolInvocationOut{}
	_, err := reg.Run(t.Context(), SearchToolName, map[string]any{"query": "hits"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "session", ToolCallID: "call"}, Effects: tools.InvocationEffects{Out: out},
	})
	testutil.FailErr(t, "search", err)
	if out.KeptResult == nil || !slices.Equal(out.KeptResult.Sources, want) {
		t.Fatalf("kept %+v, want every address of %v", out.KeptResult, want)
	}
	for _, address := range want[1:] {
		if !strings.Contains(out.KeptResult.Text, address) {
			t.Errorf("the kept result lacks %s", address)
		}
	}
}
