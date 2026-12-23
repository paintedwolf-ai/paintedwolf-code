package webresearch

import (
	"fmt"
	"slices"
	"strings"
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
		"range": {Offset: 3, Limit: 2},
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
