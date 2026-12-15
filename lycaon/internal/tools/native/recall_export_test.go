package native

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExportRecallResultOriginBoundToIncludedRecordsAndConservativeCustody(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	tctx := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-rec-1"},
		Identity: tools.InvocationIdentity{
			SessionID:  "sess-rec",
			MessageID:  "msg-rec-1",
			ToolCallID: "rec-call-1",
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
	out, err := exportRecallResult(context.Background(), tctx, "mixed.json", res, 0)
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
	tightCtx.Invocation.ID = "inv-rec-partial"
	tightCtx.Host.MaxToolSpillBytes = len(fullBytes) - 40 // forces drop of hit 1
	partOut, err := exportRecallResult(context.Background(), tightCtx, "partial.json", res, 0)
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
	tctx.Invocation.ID = "inv-rec-history"
	histRes := &recall.Result{
		Resolution: recall.ResolutionMatched,
		History:    &recall.HistoryPage{},
	}
	_, err = exportRecallResult(context.Background(), tctx, "history.json", histRes, 0)
	testutil.FailErr(t, "exportRecallResult history", err)
	histAssess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "history.json", true)
	testutil.FailErr(t, "inspect history.json custody", err)
	if !histAssess.Found || !histAssess.ExternalUntrusted || histAssess.Custody != scratchexport.CustodyMixed || histAssess.ExactMappingValid {
		t.Fatalf("history export must preserve conservative mixed custody and ExactMappingValid=false: %+v", histAssess)
	}

	tctx.Invocation.ID = "inv-rec-worker-history"
	recRes := &recall.Result{
		Resolution: recall.ResolutionMatched,
		Record:     &recall.RecordResult{View: "worker.history", Data: map[string]any{"events": []any{}}},
	}
	_, err = exportRecallResult(context.Background(), tctx, "worker-history.json", recRes, 0)
	testutil.FailErr(t, "exportRecallResult worker.history", err)
	recAssess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "worker-history.json", true)
	testutil.FailErr(t, "inspect worker-history.json custody", err)
	if !recAssess.Found || !recAssess.ExternalUntrusted || recAssess.Custody != scratchexport.CustodyMixed || recAssess.ExactMappingValid {
		t.Fatalf("worker.history export must preserve conservative mixed custody: %+v", recAssess)
	}

	// 4. Late publication failure on a large ExportMode result preserves the
	// ordinary bounded inline response and retry info WITHOUT broadening inline
	// exposure (no 120-line complete bodies, capped to DefaultLimit=20),
	// WITHOUT extra SourceContext attribution, and WITHOUT issuing another call.
	bigHits := make([]recall.Hit, 25)
	longBody := make([]string, 120)
	for i := range longBody {
		longBody[i] = fmt.Sprintf("complete-retained-body-line-%03d", i+1)
	}
	for i := range bigHits {
		bigHits[i] = recall.Hit{
			HitID:         fmt.Sprintf("big-%02d", i+1),
			Handle:        fmt.Sprintf("read#%d", i+1),
			SessionID:     "sess-rec",
			Kind:          "source_read",
			Tool:          "read",
			Path:          fmt.Sprintf("file%02d.go", i+1),
			Body:          longBody,
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{{ProjectID: "p1", RootID: "r1", Path: fmt.Sprintf("file%02d.go", i+1), EntryKind: api.NavigationEntryKindFile}}},
		}
	}
	bigRes := &recall.Result{
		Resolution:  recall.ResolutionMatched,
		ScopeStated: "subtree",
		QueryStated: "big",
		Count:       recall.Count{Value: len(bigHits), Relation: recall.RelationExact},
		Hits:        bigHits,
	}
	// Pre-create the destination so PublishSaveAs fails late with ErrDestinationExists.
	testutil.FailErr(t, "seed existing late-fail.json", os.WriteFile(filepath.Join(scratchRoot, "late-fail.json"), []byte("occupied"), 0o600))
	failCtx := tctx
	failCtx.Invocation.ID = "inv-rec-late-fail"
	failCtx.Effects.Out = &tools.ToolInvocationOut{}
	lateOut, err := exportRecallResult(context.Background(), failCtx, "late-fail.json", bigRes, 0)
	testutil.FailErr(t, "exportRecallResult late publication failure", err)
	if strings.Contains(lateOut, "complete-retained-body-line-120") {
		t.Fatalf("late publication failure broadened inline exposure with full retained body")
	}
	var lateEnv struct {
		Hits        []recall.Hit `json:"hits"`
		Truncated   bool         `json:"truncated"`
		ExportError struct {
			Code               string `json:"code"`
			Path               string `json:"path"`
			OperationCompleted bool   `json:"operation_completed"`
			RerunOperation     bool   `json:"rerun_operation"`
			ExportAction       string `json:"export_action"`
			Detail             string `json:"detail"`
		} `json:"export_error"`
	}
	testutil.FailErr(t, "unmarshal late failure fallback", json.Unmarshal([]byte(lateOut), &lateEnv))
	if len(lateEnv.Hits) != recall.DefaultLimit || !lateEnv.Truncated {
		t.Fatalf("expected ordinary bounded inline fallback (%d hits, truncated=true), got %d hits truncated=%v", recall.DefaultLimit, len(lateEnv.Hits), lateEnv.Truncated)
	}
	for i, h := range lateEnv.Hits {
		if len(h.Body) != 0 {
			t.Fatalf("hit %d unexpectedly carried inline body when len(hits)=%d > BodyInlineMaxHits", i, len(lateEnv.Hits))
		}
	}
	if lateEnv.ExportError.Code != "SCRATCH_EXPORT_DESTINATION_EXISTS" ||
		lateEnv.ExportError.Path != "@scratch/late-fail.json" ||
		!lateEnv.ExportError.OperationCompleted ||
		lateEnv.ExportError.RerunOperation ||
		lateEnv.ExportError.ExportAction != "choose_new_destination" {
		t.Fatalf("unexpected non-rerunning export_error on late failure: %+v", lateEnv.ExportError)
	}
	if strings.Contains(lateEnv.ExportError.Detail, scratchRoot) || strings.Contains(lateOut, scratchRoot) {
		t.Fatalf("export_error leaked raw host scratch path %q in provider envelope: %s", scratchRoot, lateOut)
	}
	// Verify SourceContext attribution was NOT broadened to omitted hits 21..25.
	if failCtx.Effects.Out.SourceContext != nil {
		for _, loc := range failCtx.Effects.Out.SourceContext.Locations {
			if loc.Path == "file25.go" {
				t.Fatalf("late publication failure attributed omitted hit beyond bounded inline window: %+v", loc)
			}
		}
	}
}
