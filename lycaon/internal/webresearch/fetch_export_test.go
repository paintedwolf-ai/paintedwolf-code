package webresearch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestFetchURLSaveAsFullSliceAndControls(t *testing.T) {
	var hits atomic.Int32
	longBody := strings.Repeat("line-of-extracted-document-content\n", 400)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(longBody))
	}))
	defer srv.Close()

	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	outcomes := scratchexport.NewMemoryOutcomeRecorder()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	reg := tools.NewRegistry()
	testutil.FailErr(t, "register fetch_url", registerFetchTool(reg, ToolDeps{
		Crawler:     NewCrawler(srv.Client().Do),
		FetchBudget: NewFetchBudget(),
	}))

	baseCtx := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-fetch-1"},
		Identity: tools.InvocationIdentity{
			SessionID:  "sess-fetch",
			MessageID:  "msg-1",
			ToolCallID: "call-1",
		},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: hostMetaRoot,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
			MaxToolSpillBytes:           64 << 20,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// 1. Negative control: absent authorizer fails closed BEFORE any HTTP fetch.
	noAuthCtx := baseCtx
	noAuthCtx.Host.AuthorizeScratchWrite = nil
	_, err := reg.Execute(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "noauth.txt",
	}, noAuthCtx)
	if !toolrejection.IsCode(err, "SCRATCH_EXPORT_WRITE_DENIED") {
		t.Fatalf("absent authorizer err = %v, want SCRATCH_EXPORT_WRITE_DENIED", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP server hit %d times with absent authorizer, want 0", hits.Load())
	}

	// 2. Negative control: stale offer (save_as absent from frozen offered schema) fails BEFORE fetch.
	staleCtx := baseCtx
	staleCtx.Turn.TurnOfferedToolSchemas = map[string]map[string]any{
		"fetch_url": {"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}},
	}
	_, err = reg.Execute(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "stale.txt",
	}, staleCtx)
	if !toolrejection.IsCode(err, "SCRATCH_EXPORT_WRITE_DENIED") {
		t.Fatalf("stale offer err = %v, want SCRATCH_EXPORT_WRITE_DENIED", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP server hit %d times on stale offer, want 0", hits.Load())
	}

	// 3. Negative control: untrusted invocation identity (bare ToolCallID without MessageID/Invocation.ID) fails BEFORE fetch.
	untrustedIDCtx := baseCtx
	untrustedIDCtx.Invocation.ID = ""
	untrustedIDCtx.Identity.MessageID = ""
	_, err = reg.Execute(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "untrusted-id.txt",
	}, untrustedIDCtx)
	if !toolrejection.IsCode(err, "SCRATCH_EXPORT_INVALID_DESTINATION") {
		t.Fatalf("untrusted identity err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP server hit %d times on untrusted identity, want 0", hits.Load())
	}

	// 4. Negative control: traversal destination fails BEFORE any HTTP fetch.
	_, err = reg.Execute(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "../escape.txt",
	}, baseCtx)
	if !toolrejection.IsCode(err, "SCRATCH_EXPORT_INVALID_DESTINATION") {
		t.Fatalf("traversal err = %v, want SCRATCH_EXPORT_INVALID_DESTINATION", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP server hit %d times on invalid save_as, want 0", hits.Load())
	}

	// 5. Negative control: Ask / read-only write denial fails BEFORE any HTTP fetch.
	askCtx := baseCtx
	askCtx.Source.ReadOnly = true
	_, err = reg.Execute(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "denied.txt",
	}, askCtx)
	if !toolrejection.IsCode(err, "SCRATCH_EXPORT_WRITE_DENIED") {
		t.Fatalf("read-only err = %v, want SCRATCH_EXPORT_WRITE_DENIED", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("HTTP server hit %d times on read-only save_as, want 0", hits.Load())
	}

	// 6. Full extracted document export (no offset/limit) saves full body with no inline body,
	// records normalized SaveAsEffect on Effects.Out, and replays cleanly on the same tc.Invocation.ID!
	rawOut, err := reg.Execute(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"save_as": "@scratch/./full.txt",
	}, baseCtx)
	testutil.FailErr(t, "fetch_url full save_as", err)
	if baseCtx.Effects.Out.SaveAsEffect == nil || baseCtx.Effects.Out.SaveAsEffect.DisplayPath != "@scratch/full.txt" {
		t.Fatalf("expected normalized SaveAsEffect recorded on Effects.Out, got %+v", baseCtx.Effects.Out.SaveAsEffect)
	}
	if strings.Contains(rawOut, "line-of-extracted-document-content") {
		t.Fatalf("inline response leaked exported body: %s", rawOut)
	}
	var receiptEnv struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal saved envelope", json.Unmarshal([]byte(rawOut), &receiptEnv))
	if receiptEnv.Saved.Path != "@scratch/full.txt" || receiptEnv.Saved.Format != scratchexport.FormatText || !receiptEnv.Saved.Complete {
		t.Fatalf("unexpected saved summary: %+v", receiptEnv.Saved)
	}
	// Replay with the exact same established host occurrence (tc.Invocation.ID)
	// returns the durable persisted receipt without re-invoking the producer Frame!
	var frameCalls atomic.Int32
	replayed, err := tools.PublishSaveAs(context.Background(), baseCtx, "@scratch/./full.txt", 0, scratchexport.OriginInput{
		Custody:           scratchexport.CustodyExternal,
		ExternalUntrusted: true,
		SourceTool:        FetchURLToolName,
		SourceURLs:        []string{srv.URL + "/doc1.txt"},
		ExactMappingValid: true,
	}, func(int64) (scratchexport.FramedPayload, error) {
		frameCalls.Add(1)
		return scratchexport.FramedPayload{}, nil
	})
	testutil.FailErr(t, "PublishSaveAs replay on established tc.Invocation.ID", err)
	if frameCalls.Load() != 0 {
		t.Fatalf("replay re-invoked Frame %d times, want 0", frameCalls.Load())
	}
	if replayed.Summary.Path != receiptEnv.Saved.Path || replayed.Summary.Bytes != receiptEnv.Saved.Bytes {
		t.Fatalf("replayed receipt mismatch: got %+v want %+v", replayed.Summary, receiptEnv.Saved)
	}
	rec, found, err := outcomes.LookupExportOutcome(context.Background(), "sess-fetch", "inv-fetch-1")
	testutil.FailErr(t, "LookupExportOutcome by tc.Invocation.ID", err)
	if !found || rec.Status != scratchexport.OutcomeStatusPublished || rec.Path != "@scratch/full.txt" {
		t.Fatalf("expected persisted outcome keyed by tc.Invocation.ID inv-fetch-1, got found=%v rec=%+v", found, rec)
	}
	savedBytes, err := os.ReadFile(filepath.Join(scratchRoot, "full.txt"))
	testutil.FailErr(t, "read saved full.txt", err)
	if string(savedBytes) != longBody {
		t.Fatalf("saved full.txt length = %d, want %d", len(savedBytes), len(longBody))
	}
	assess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-fetch", "full.txt", true)
	testutil.FailErr(t, "inspect full.txt custody", err)
	if !assess.Found || !assess.ExternalUntrusted || assess.Custody != scratchexport.CustodyExternal || !assess.ExactMappingValid {
		t.Fatalf("unexpected custody for fetch_url export: %+v", assess)
	}

	// 7. Explicit offset/limit selects exact 1-based line slice from cached version (no extra HTTP fetch!).
	sliceCtx := baseCtx
	sliceCtx.Invocation.ID = "inv-fetch-2"
	sliceCtx.Identity.ToolCallID = "call-2"
	_, err = reg.Execute(context.Background(), "fetch_url", map[string]any{
		"url":     srv.URL + "/doc1.txt",
		"offset":  2,
		"limit":   3,
		"save_as": "slice.txt",
	}, sliceCtx)
	testutil.FailErr(t, "fetch_url slice save_as", err)
	if hits.Load() != 1 {
		t.Fatalf("expected cached fetch with 1 total HTTP hit, got %d", hits.Load())
	}
	sliceBytes, err := os.ReadFile(filepath.Join(scratchRoot, "slice.txt"))
	testutil.FailErr(t, "read slice.txt", err)
	wantSlice := strings.Join([]string{
		"line-of-extracted-document-content",
		"line-of-extracted-document-content",
		"line-of-extracted-document-content",
	}, "\n")
	if string(sliceBytes) != wantSlice {
		t.Fatalf("slice.txt = %q, want %q", string(sliceBytes), wantSlice)
	}
}
