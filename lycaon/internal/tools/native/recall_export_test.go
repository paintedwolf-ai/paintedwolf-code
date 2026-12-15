package native

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestExportRecallResultOriginBoundToIncludedRecordsAndConservativeCustody(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:    "sess-rec",
			MessageID:    "msg-rec-1",
			ToolCallID:   "rec-call-1",
			InvocationID: "inv-rec-1",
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

	// 1. Mixed-origin unwindowed evidence query binds CustodyMixed + per-record
	// provenance and NEVER marks transformed JSON as exact source.
	res := &recall.Result{
		Resolution:  recall.ResolutionMatched,
		ScopeStated: "subtree",
		QueryStated: "auth",
		Count:       recall.Count{Value: 2, Relation: recall.RelationExact},
		Hits: []recall.Hit{
			{HitID: "h1", Handle: "read#1", Kind: "source_read", Tool: "read", Path: "auth.go", Body: []string{"func Auth() {}"}},
			{HitID: "h2", Handle: "fetch_url#2", Kind: "web_fetch", Tool: "fetch_url", URL: "https://docs.example.test/auth", Untrusted: true, Body: []string{"external doc body that is longer"}},
		},
	}
	out, err := exportRecallResult(context.Background(), tctx, "mixed.json", res, `{}`, 0)
	testutil.FailErr(t, "exportRecallResult mixed", err)

	var env struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal recall saved envelope", json.Unmarshal([]byte(out), &env))
	if env.Saved.Path != "@scratch/mixed.json" || env.Saved.Format != scratchexport.FormatJSON || !env.Saved.Complete {
		t.Fatalf("unexpected saved summary: %+v", env.Saved)
	}
	if env.Saved.Rows == nil || *env.Saved.Rows != 2 || env.Saved.OriginalTotal == nil || *env.Saved.OriginalTotal != 2 {
		t.Fatalf("unexpected row/total counts: %+v", env.Saved)
	}

	assess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "mixed.json", true)
	testutil.FailErr(t, "inspect mixed.json custody", err)
	if !assess.Found || assess.Custody != scratchexport.CustodyMixed || !assess.ExternalUntrusted || assess.ExactMappingValid {
		t.Fatalf("transformed JSON must preserve CustodyMixed and ExactMappingValid=false: %+v", assess)
	}
	if !slices.Equal(assess.SourceURLs, []string{"https://docs.example.test/auth"}) {
		t.Fatalf("source URLs = %v, want [https://docs.example.test/auth]", assess.SourceURLs)
	}

	// 2. Origin is bound ONLY to included records AFTER framing: under a tight
	// ceiling that includes only hit 0 (local) and drops hit 1 (external),
	// provenance must reflect ONLY hit 0 (CustodyLocal, 0 external URLs) and
	// emit an actionable continuation!
	fullBytes, err := os.ReadFile(filepath.Join(scratchRoot, "mixed.json"))
	testutil.FailErr(t, "read mixed.json", err)
	tightCtx := tctx
	tightCtx.Identity.InvocationID = "inv-rec-partial"
	tightCtx.Host.MaxToolSpillBytes = len(fullBytes) - 40 // forces drop of hit 1
	partOut, err := exportRecallResult(context.Background(), tightCtx, "partial.json", res, `{}`, 0)
	testutil.FailErr(t, "exportRecallResult partial", err)
	var partEnv struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal partial envelope", json.Unmarshal([]byte(partOut), &partEnv))
	if partEnv.Saved.Complete || !partEnv.Saved.ExportTruncated || partEnv.Saved.Rows == nil || *partEnv.Saved.Rows != 1 {
		t.Fatalf("expected 1 included hit on partial export, got %+v", partEnv.Saved)
	}
	if partEnv.Saved.Continuation == nil {
		t.Fatalf("expected actionable continuation on partial export: %+v", partEnv.Saved)
	}
	partAssess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "partial.json", true)
	testutil.FailErr(t, "inspect partial.json custody", err)
	if !partAssess.Found || partAssess.Custody != scratchexport.CustodyLocal || partAssess.ExternalUntrusted || len(partAssess.SourceURLs) != 0 || len(partAssess.Record.Ranges) != 1 {
		t.Fatalf("omitted external hit leaked into partial.json provenance: %+v", partAssess)
	}

	// 3. History and mixed record views preserve conservative mixed/external custody.
	tctx.Identity.InvocationID = "inv-rec-history"
	histRes := &recall.Result{
		Resolution: recall.ResolutionMatched,
		History:    &recall.HistoryPage{},
	}
	_, err = exportRecallResult(context.Background(), tctx, "history.json", histRes, `{"history":{}}`, 0)
	testutil.FailErr(t, "exportRecallResult history", err)
	histAssess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "history.json", true)
	testutil.FailErr(t, "inspect history.json custody", err)
	if !histAssess.Found || !histAssess.ExternalUntrusted || histAssess.Custody != scratchexport.CustodyMixed || histAssess.ExactMappingValid {
		t.Fatalf("history export must preserve conservative mixed custody and ExactMappingValid=false: %+v", histAssess)
	}

	tctx.Identity.InvocationID = "inv-rec-worker-history"
	recRes := &recall.Result{
		Resolution: recall.ResolutionMatched,
		Record:     &recall.RecordResult{View: "worker.history", Payload: json.RawMessage(`{"events":[]}`)},
	}
	_, err = exportRecallResult(context.Background(), tctx, "worker-history.json", recRes, `{"record":{"view":"worker.history","payload":{"events":[]}}}`, 0)
	testutil.FailErr(t, "exportRecallResult worker.history", err)
	recAssess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "worker-history.json", true)
	testutil.FailErr(t, "inspect worker-history.json custody", err)
	if !recAssess.Found || !recAssess.ExternalUntrusted || recAssess.Custody != scratchexport.CustodyMixed || recAssess.ExactMappingValid {
		t.Fatalf("worker.history export must preserve conservative mixed custody: %+v", recAssess)
	}
}
