package webresearch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// A fetch whose request was refused on the way is reported as refused although
// a page came back, and then nothing of it is saved or recorded as an export.
func TestRefusedFetchSavesNothing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const blocked = "blocked.example.test"
	confine.SetEgressResolver(func(_ context.Context, _ confine.EgressCommand, endpoint egressproxy.Endpoint, _ *confine.EgressDetectionCitation) bool {
		return !strings.HasPrefix(endpoint.Host, blocked)
	})
	t.Cleanup(func() { confine.SetEgressResolver(nil) })
	confine.SetEgressPosture(confine.PostureAsk)
	t.Cleanup(func() { confine.SetEgressPosture(confine.PostureObserve) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".svg") {
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1" height="1"></svg>`))
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("page text"))
	}))
	defer srv.Close()
	crawler := NewCrawler(func(ctx context.Context, req outboundhttp.Request) (outboundhttp.Response, error) {
		res, err := loopbackOnlyExchange(ctx, req)
		if refused := egressgate.AwaitHost(ctx, blocked); refused == nil {
			t.Error("the request was not refused")
		}
		return res, err
	})
	crawler.interval = 0
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register fetch_url", registerFetchTool(reg, ToolDeps{Crawler: crawler, FetchBudget: NewFetchBudget(DefaultFetchURLLimits())}))

	for _, page := range []string{"/page.txt", "/image.svg"} {
		t.Run(page, func(t *testing.T) {
			scratchDir, outcomes := t.TempDir(), newMemOutcomeStore()
			_, err := reg.Run(t.Context(), FetchURLToolName, map[string]any{"url": srv.URL + page, "save_as": "saved.txt"}, tools.ToolContext{
				Invocation: tools.Invocation{ID: "inv-refused"},
				Identity:   tools.InvocationIdentity{SessionID: "sess-refused", ToolCallID: "call-refused" + page},
				Host: tools.InvocationHost{
					SessionScratchDir:           scratchDir,
					SessionScratchExportMetaDir: t.TempDir(),
					ScratchExport:               scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes),
					AuthorizeScratchWrite:       func(context.Context, scratch.Destination) error { return nil },
					MaxToolSpillBytes:           1 << 20,
				},
				Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			})
			if !isRejectCode(err, policycode.WebSearchHostDenied) {
				t.Fatalf("fetch = %v, want the refusal", err)
			}
			entries, err := os.ReadDir(scratchDir)
			testutil.FailErr(t, "list scratch", err)
			if len(entries) != 0 || len(outcomes.records) != 0 {
				t.Fatalf("a refused fetch left files=%v outcomes=%+v", entries, outcomes.records)
			}
		})
	}
}
