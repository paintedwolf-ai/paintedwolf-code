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

func TestExportRecallResultMixedCustodyPartialEnvelopeAndRecordViews(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-rec", ToolCallID: "rec-call-1"},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: hostMetaRoot,
			ScratchExport:               svc,
			MaxToolSpillBytes:           64 << 20,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// 1. Mixed-origin unwindowed evidence query binds CustodyMixed + per-record provenance.
	res := &recall.Result{
		Resolution:  recall.ResolutionAnswered,
		ScopeStated: "subtree",
		QueryStated: "auth",
		Count:       recall.Count{Value: 2, Relation: recall.RelationExact},
		Hits: []recall.Hit{
			{HitID: "h1", Handle: "read#1", Kind: "source_read", Tool: "read", Path: "auth.go", Body: []string{"func Auth() {}"}},
			{HitID: "h2", Handle: "fetch_url#2", Kind: "web_fetch", Tool: "fetch_url", URL: "https://docs.example.test/auth", Untrusted: true, Body: []string{"external doc body"}},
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

	// Saved file is valid JSON containing both hits.
	savedBytes, err := os.ReadFile(filepath.Join(scratchRoot, "mixed.json"))
	testutil.FailErr(t, "read mixed.json", err)
	var savedDoc map[string]any
	testutil.FailErr(t, "unmarshal mixed.json", json.Unmarshal(savedBytes, &savedDoc))
	hitsSlice, ok := savedDoc["hits"].([]any)
	if !ok || len(hitsSlice) != 2 {
		t.Fatalf("expected 2 hits in mixed.json, got %v", savedDoc["hits"])
	}

	// Verify CustodyMixed and external URL preserved under HostMetaRoot.
	assess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "mixed.json", true)
	testutil.FailErr(t, "inspect mixed.json custody", err)
	if !assess.Found || assess.Custody != scratchexport.CustodyMixed || !assess.ExternalUntrusted || !assess.ExactMappingValid {
		t.Fatalf("unexpected mixed custody assessment: %+v", assess)
	}
	if !slices.Equal(assess.SourceURLs, []string{"https://docs.example.test/auth"}) {
		t.Fatalf("source URLs = %v, want [https://docs.example.test/auth]", assess.SourceURLs)
	}
	if len(assess.Record.Ranges) != 2 || assess.Record.Ranges[0].Custody != scratchexport.CustodyLocal || assess.Record.Ranges[1].Custody != scratchexport.CustodyExternal {
		t.Fatalf("per-record provenance mismatch: %+v", assess.Record.Ranges)
	}

	// 2. Record view (e.g. scan.list) uses shared single-response JSON publisher.
	tctx.Identity.ToolCallID = "rec-call-2"
	recRes := &recall.Result{
		Resolution: recall.ResolutionAnswered,
		Record:     &recall.RecordResult{View: "scan.list", Payload: json.RawMessage(`{"scans":[{"id":"s1"}]}`)},
	}
	recOut, err := exportRecallResult(context.Background(), tctx, "scans.json", recRes, `{"record":{"view":"scan.list","payload":{"scans":[{"id":"s1"}]}}}`, 0)
	testutil.FailErr(t, "exportRecallResult record view", err)
	var recEnv struct {
		View  string                     `json:"view"`
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal record saved envelope", json.Unmarshal([]byte(recOut), &recEnv))
	if recEnv.View != "scan.list" || recEnv.Saved.Path != "@scratch/scans.json" || !recEnv.Saved.Complete {
		t.Fatalf("unexpected record view saved envelope: %+v", recEnv)
	}
}
