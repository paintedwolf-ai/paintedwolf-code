package webresearch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type countingDirectDiscoverer struct {
	hits  []WebHit
	calls *atomic.Int32
}

func (d *countingDirectDiscoverer) Search(_ context.Context, req DirectRequest) ([]WebHit, error) {
	d.calls.Add(1)
	if req.MaxResults > 0 && req.MaxResults < len(d.hits) {
		return append([]WebHit(nil), d.hits[:req.MaxResults]...), nil
	}
	return append([]WebHit(nil), d.hits...), nil
}

func TestWebSearchSaveAsControlledSelectionReplayAndPreflight(t *testing.T) {
	ctx := t.Context()
	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	outcomes := newMemOutcomeStore()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	var discoverCalls atomic.Int32
	hits := []WebHit{
		{Title: "One", URL: "https://example.com/1", Snippet: "first", Provider: "direct"},
		{Title: "Two", URL: "https://example.com/2", Snippet: "second", Provider: "direct"},
		{Title: "Three", URL: "https://example.com/3", Snippet: "third", Provider: "direct"},
	}

	reg := tools.NewDefaultRegistry()
	deps := ToolDeps{
		Crawler:     newTestCrawler(),
		Discovery:   NewDiscovery(newTestCrawler()),
		FetchBudget: NewFetchBudget(DefaultFetchURLLimits()),
	}
	factory := func(_ context.Context, _ tools.ToolContext) DirectDiscoverer {
		return &countingDirectDiscoverer{hits: hits, calls: &discoverCalls}
	}
	testutil.FailErr(t, "RegisterToolsWithFactory", RegisterToolsWithFactory(reg, deps, func() DirectDiscovererFactory { return factory }))

	baseCtx := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-search-1"},
		Identity:   tools.InvocationIdentity{SessionID: "sess-search", MessageID: "msg-search-1", ToolCallID: "call-1"},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: metaDir,
			MaxToolSpillBytes:           1 << 20,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratch.Destination) error { return nil },
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// 1. Preflight rejections (invalid path and denied write) use distinct occurrences and must not invoke search.
	traversalCtx := baseCtx
	traversalCtx.Invocation.ID = "inv-search-traversal"
	if _, err := reg.Run(ctx, SearchToolName, map[string]any{"query": "widget", "save_as": "../escape.json"}, traversalCtx); err == nil {
		t.Fatal("expected traversal save_as rejection")
	}
	deniedCtx := baseCtx
	deniedCtx.Invocation.ID = "inv-search-denied"
	deniedCtx.Host.AuthorizeScratchWrite = func(context.Context, scratch.Destination) error {
		return scratchexport.ErrWriteNotAuthorized
	}
	if _, err := reg.Run(ctx, SearchToolName, map[string]any{"query": "widget", "save_as": "denied.json"}, deniedCtx); err == nil {
		t.Fatal("expected write-denied save_as rejection")
	}
	if got := discoverCalls.Load(); got != 0 {
		t.Fatalf("discover calls on preflight reject = %d, want 0", got)
	}

	// 2. Authorized web_search with limit=2 and save_as exports selected JSON and returns compact receipt.
	raw, err := reg.Run(ctx, SearchToolName, map[string]any{
		"query":   "widget guide",
		"limit":   2,
		"save_as": "results.json",
	}, baseCtx)
	testutil.FailErr(t, "web_search save_as", err)
	if got := discoverCalls.Load(); got != 1 {
		t.Fatalf("discover calls after initial save_as = %d, want 1", got)
	}

	var env struct {
		Saved       scratchexport.SavedSummary `json:"saved"`
		Query       string                     `json:"query"`
		ResultCount int                        `json:"result_count"`
	}
	testutil.FailErr(t, "decode compact envelope", json.Unmarshal([]byte(raw), &env))
	if env.Saved.Path != "@scratch/results.json" {
		t.Fatalf("saved.path = %q, want @scratch/results.json", env.Saved.Path)
	}
	if env.Saved.Rows == nil || *env.Saved.Rows != 2 {
		t.Fatalf("saved.rows = %v, want 2", env.Saved.Rows)
	}
	if env.Query != "widget guide" || env.ResultCount != 2 {
		t.Fatalf("unexpected envelope metadata: %+v", env)
	}

	savedBytes, err := os.ReadFile(filepath.Join(scratchDir, "results.json"))
	testutil.FailErr(t, "read saved results.json", err)
	var saved WebSearchResult
	testutil.FailErr(t, "decode saved WebSearchResult", json.Unmarshal(savedBytes, &saved))
	if len(saved.Results) != 2 || saved.Results[0].URL != "https://example.com/1" || saved.Results[1].URL != "https://example.com/2" {
		t.Fatalf("unexpected saved search selection: %+v", saved.Results)
	}

	// Verify external custody and source URLs at rest.
	inspected, err := svc.Inspect(metaDir, scratchDir, "sess-search", "results.json", true)
	testutil.FailErr(t, "Inspect saved search export", err)
	if !inspected.Found || inspected.Custody != scratchexport.CustodyExternal || !inspected.ExternalUntrusted {
		t.Fatalf("expected external untrusted custody, got %+v", inspected)
	}
	if len(inspected.SourceURLs) != 2 {
		t.Fatalf("expected 2 source URLs, got %+v", inspected.SourceURLs)
	}

	// 3. Same-occurrence replay after removing working copy returns recorded compact response with 0 extra searches.
	testutil.FailErr(t, "remove working copy", os.Remove(filepath.Join(scratchDir, "results.json")))
	replayedRaw, err := reg.Run(ctx, SearchToolName, map[string]any{
		"query":   "widget guide",
		"limit":   2,
		"save_as": "results.json",
	}, baseCtx)
	testutil.FailErr(t, "web_search save_as replay", err)
	if replayedRaw != raw {
		t.Fatalf("replayed envelope mismatch:\ngot:  %s\nwant: %s", replayedRaw, raw)
	}
	if got := discoverCalls.Load(); got != 1 {
		t.Fatalf("discover calls after replay = %d, want 1", got)
	}
	if _, err := os.Stat(filepath.Join(scratchDir, "results.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("replay must not recreate removed working copy, stat err = %v", err)
	}
}
