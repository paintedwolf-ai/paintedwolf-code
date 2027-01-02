package providerwire

import (
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func digestOf(s string) [sha256.Size]byte { return sha256.Sum256([]byte(s)) }

func TestBreakLedgerSummaryPublicationPlusUnrelatedSurvivorEdit(t *testing.T) {
	tracker := &promptCacheHitTracker{}
	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	scope := observability.PromptCacheScope{SessionID: "s1", AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}
	t0 := time.Unix(1000, 0)

	req1 := modelcall.CompletionRequest{
		Model: "claude-sonnet",
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "m1", Ord: 1, Role: api.MessageRoleUser, Content: "row1"},
			{ID: "m2", Ord: 2, Role: api.MessageRoleAssistant, Content: "row2"},
			{ID: "m3", Ord: 3, Role: api.MessageRoleUser, Content: "survivor-v1", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
		Provenance: &modelcall.PromptProvenance{
			AgentID:     "coordinator",
			DispatchSeq: 1,
			AttemptID:   "a1",
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, ContentDigest: digestOf("standing"), ByteLen: 100, MessageIndex: 0},
				{SourceID: "history:m1", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 1, Revision: "gen:0", ContentDigest: digestOf("row1"), ByteLen: 100, MessageIndex: 1},
				{SourceID: "history:m2", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 2, OrdThrough: 2, Revision: "gen:0", ContentDigest: digestOf("row2"), ByteLen: 100, MessageIndex: 2},
				{SourceID: "history:m3", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 3, OrdThrough: 3, Revision: "gen:0", ContentDigest: digestOf("survivor-v1"), ByteLen: 100, MessageIndex: 3},
			},
		},
	}
	obs1 := tracker.note(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1000, CacheCreationInputTokens: 1000}, t0, t0.Add(time.Second), false)
	testutil.FailErr(t, "validate initial write", ValidateBreakLedger(obs1))

	// Request 2: valid summary publication covering ordinals 1..2 PLUS an
	// unrelated unauthorized edit to surviving row m3 (ord 3).
	req2 := modelcall.CompletionRequest{
		Model: "claude-sonnet",
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "sum1", Role: api.MessageRoleUser, Content: "summary-1-2"},
			{ID: "m3", Ord: 3, Role: api.MessageRoleUser, Content: "survivor-MUTATED", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
		Provenance: &modelcall.PromptProvenance{
			AgentID:     "coordinator",
			DispatchSeq: 2,
			AttemptID:   "a2",
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, ContentDigest: digestOf("standing"), ByteLen: 100, MessageIndex: 0},
				{SourceID: "history:summary:sum1", Tier: modelcall.PromptSourceTierHistory, Revision: "gen:1", ContentDigest: digestOf("summary-1-2"), ByteLen: 100, MessageIndex: 1},
				{SourceID: "history:m3", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 3, OrdThrough: 3, Revision: "gen:1", ContentDigest: digestOf("survivor-MUTATED"), ByteLen: 100, MessageIndex: 2},
			},
			Receipts: []modelcall.PromptChangeReceipt{
				{Kind: modelcall.ReceiptSummaryPublished, Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 2, Reason: "view_changed", Revision: "gen:1"},
				{Kind: modelcall.ReceiptSummaryPublished, Tier: modelcall.PromptSourceTierHistory, SourceID: "history:summary:sum1", Reason: "view_changed", Revision: "gen:1"},
			},
		},
	}
	obs2 := tracker.note(scope, req2, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1000, CacheReadInputTokens: 300, CacheCreationInputTokens: 700}, t0.Add(5*time.Second), t0.Add(6*time.Second), false)

	var sawAuthorizedPub, sawResidualSurvivor bool
	for _, ch := range obs2.SemanticChanges {
		if ch.SourceID == "history:m1" && ch.Cause == observability.BreakCauseAuthorizedChange && !ch.Unattributed {
			sawAuthorizedPub = true
		}
		if ch.SourceID == "history:m3" && ch.Cause == observability.BreakCauseHostEdit && ch.Unattributed {
			sawResidualSurvivor = true
		}
	}
	if !sawAuthorizedPub {
		t.Fatalf("expected authorized summary publication change, got %+v", obs2.SemanticChanges)
	}
	if !sawResidualSurvivor {
		t.Fatalf("expected residual unattributed survivor edit on m3, got %+v", obs2.SemanticChanges)
	}
	sum := 0
	for _, w := range obs2.PhysicalWrites {
		sum += w.Tokens
	}
	if sum != 700 {
		t.Fatalf("physical writes sum = %d, want 700 (%+v)", sum, obs2.PhysicalWrites)
	}
	if err := ValidateBreakLedger(obs2); err == nil {
		t.Fatal("ValidateBreakLedger must fail on unattributed history edit")
	}
}

func TestBreakLedgerToolsChangeDoesNotMaskIllegalHistoryEdit(t *testing.T) {
	tracker := &promptCacheHitTracker{}
	policy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}
	scope := observability.PromptCacheScope{SessionID: "s2", AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}
	t0 := time.Unix(2000, 0)

	request := func(provider, phase, history string, seq uint64) modelcall.CompletionRequest {
		input := tools.ToolMeta{Name: "submit_verdict"}
		lookup := tools.ToolMeta{Name: "mcp_lookup", Source: tools.ToolSourceMCP, SourceID: provider, ArgsSchema: map[string]any{"type": "object", "properties": map[string]any{provider: map[string]any{"type": "string"}}}}
		meta := input
		meta.ArgsSchema = map[string]any{"type": "object", "properties": map[string]any{phase: map[string]any{"type": "string"}}}
		req := modelcall.CompletionRequest{
			Model: "claude-sonnet",
			Tools: []tools.ToolMeta{meta, lookup},
			Messages: []api.Message{
				{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
				{ID: "m1", Ord: 1, Role: api.MessageRoleUser, Content: history, PromptCacheBreakpoint: api.PromptCacheTierHistory},
			},
		}
		req.Provenance = modelcall.BuildPromptProvenance(req.Messages, req.Tools, scope.SessionID, scope.AgentID, "surface")
		req.Provenance.DispatchSeq = seq
		req.Provenance.ToolSelection = make(modelcall.ToolSelection)
		req.Provenance.ToolSelection.Decide(input, meta, modelcall.ToolSurface, modelcall.ToolCommandEffects, meta.ArgsSchema)
		req.Provenance.ToolSelection.Decide(lookup, lookup, modelcall.ToolBinding, "", nil)
		return req
	}
	req1 := request("first", "initial", "orig", 1)
	tracker.note(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1000, CacheCreationInputTokens: 1000}, t0, t0.Add(time.Second), false)

	failed := request("second", "replacement", "orig", 2)
	// A failed dispatch must not advance the selection baseline.
	attempt := tracker.note(scope, failed, policy, modelcall.TokenUsage{}, t0.Add(2*time.Second), t0.Add(3*time.Second), true)
	if attempt.UnattributedEdits != 1 {
		t.Fatalf("binding change excused a schema mutation: %+v", attempt.SemanticChanges)
	}
	req2 := request("first", "replacement", "tampered", 3)
	obs2 := tracker.note(scope, req2, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1000, CacheCreationInputTokens: 1000}, t0.Add(5*time.Second), t0.Add(6*time.Second), false)

	if obs2.FirstDifference != prefixToolsChanged {
		t.Fatalf("FirstDifference = %q, want %q", obs2.FirstDifference, prefixToolsChanged)
	}
	var sawToolChange, sawHistoryEdit bool
	for _, ch := range obs2.SemanticChanges {
		if ch.SourceID == "tool:submit_verdict" && ch.Cause == observability.BreakCauseAuthorizedChange && ch.ReceiptReason == string(modelcall.ToolCommandEffects) {
			sawToolChange = true
		}
		if ch.SourceID == "history:m1" && ch.Cause == observability.BreakCauseHostEdit && ch.Unattributed {
			sawHistoryEdit = true
		}
	}
	if !sawToolChange || !sawHistoryEdit {
		t.Fatalf("tools change masked history edit: %+v", obs2.SemanticChanges)
	}
	// Physical writes must attribute once to earliest boundary (tools) using
	// provider totals (without inventing byte-prorated token splits), while
	// recording modeled unchanged downstream bytes.
	if len(obs2.PhysicalWrites) != 1 ||
		obs2.PhysicalWrites[0].Tokens != 1000 ||
		obs2.PhysicalWrites[0].BoundaryTier != "tools" ||
		obs2.PhysicalWrites[0].AttributionBasis != attributionBasisProviderTotal ||
		obs2.PhysicalWrites[0].DownstreamUnchangedBlocks != 2 ||
		obs2.PhysicalWrites[0].ModeledDownstreamBytes != req1.Provenance.Sources[1].ByteLen+req1.Provenance.Sources[2].ByteLen {
		t.Fatalf("unexpected physical writes: %+v", obs2.PhysicalWrites)
	}
}

func TestBreakLedgerNoChangeExpiryAndValidationFailures(t *testing.T) {
	tracker := &promptCacheHitTracker{}
	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	scope := observability.PromptCacheScope{SessionID: "s3", AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}
	t0 := time.Unix(3000, 0)

	req := modelcall.CompletionRequest{
		Model: "claude-sonnet",
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "m1", Ord: 1, Role: api.MessageRoleUser, Content: "hello", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
	}
	tracker.note(scope, req, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1000, CacheCreationInputTokens: 1000}, t0, t0.Add(time.Second), false)

	// 10 minutes later, zero content changes, provider rewrites all 1000 tokens.
	obs := tracker.note(scope, req, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1000, CacheCreationInputTokens: 1000}, t0.Add(10*time.Minute), t0.Add(10*time.Minute+time.Second), false)
	if len(obs.SemanticChanges) != 0 {
		t.Fatalf("no-change expiry reported semantic changes: %+v", obs.SemanticChanges)
	}
	if len(obs.PhysicalWrites) != 1 || obs.PhysicalWrites[0].Cause != observability.BreakCauseExpiry || obs.PhysicalWrites[0].Tokens != 1000 {
		t.Fatalf("no-change expiry physical writes = %+v", obs.PhysicalWrites)
	}
	testutil.FailErr(t, "validate expiry", ValidateBreakLedger(obs))

	// Unmatched attribution totals MUST fail ValidateBreakLedger.
	bad := obs
	bad.PhysicalWrites = []observability.PromptCachePhysicalWrite{{Cause: observability.BreakCauseExpiry, Tokens: 999}}
	if err := ValidateBreakLedger(bad); err == nil {
		t.Fatal("ValidateBreakLedger must fail on unmatched attribution totals")
	}
}

func TestBreakLedgerRetryRefreshAndLateResponseIsolation(t *testing.T) {
	tracker := &promptCacheHitTracker{}
	policy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}
	fgScope := observability.PromptCacheScope{SessionID: "s4", AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}
	refreshScope := observability.PromptCacheScope{SessionID: "s4", AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet", Purpose: modelcall.DispatchPurposeRefresh}
	t0 := time.Unix(4000, 0)

	req1 := modelcall.CompletionRequest{
		Model: "claude-sonnet",
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "m1", Ord: 1, Role: api.MessageRoleUser, Content: "hello", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
		Provenance: &modelcall.PromptProvenance{DispatchSeq: 2, AttemptID: "fg-2"},
	}
	tracker.note(fgScope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1000, CacheCreationInputTokens: 1000}, t0, t0.Add(time.Second), false)

	// Refresh call on same session MUST NOT overwrite foreground baseline.
	refreshReq := req1
	refreshReq.Messages = []api.Message{{ID: "sys", Role: api.MessageRoleSystem, Content: "refresh-only"}}
	refreshReq.Provenance = &modelcall.PromptProvenance{DispatchSeq: 99, AttemptID: "ref-1"}
	refreshReq.Debug.ProducerKind = modelcall.ProducerRefresh
	refObs := tracker.note(refreshScope, refreshReq, policy, modelcall.TokenUsage{Present: true, PromptTokens: 500, CacheCreationInputTokens: 500}, t0.Add(2*time.Second), t0.Add(3*time.Second), false)
	if len(refObs.PhysicalWrites) != 1 || refObs.PhysicalWrites[0].Cause != observability.BreakCauseRefreshMiss {
		t.Fatalf("refresh miss cause = %+v", refObs.PhysicalWrites)
	}

	// Late foreground response (DispatchSeq 1 < 2) MUST NOT replace baseline.
	lateReq := req1
	lateReq.Messages = []api.Message{{ID: "sys", Role: api.MessageRoleSystem, Content: "stale-standing"}}
	lateReq.Provenance = &modelcall.PromptProvenance{DispatchSeq: 1, AttemptID: "fg-1"}
	lateObs := tracker.note(fgScope, lateReq, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1000}, t0.Add(4*time.Second), t0.Add(5*time.Second), false)
	if !lateObs.LateResponse {
		t.Fatal("late response not flagged")
	}

	// Next foreground request with unchanged m1 + lawful append m2 sees ZERO unattributed edits.
	req3 := modelcall.CompletionRequest{
		Model: "claude-sonnet",
		Messages: []api.Message{
			{ID: "sys", Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{ID: "m1", Ord: 1, Role: api.MessageRoleUser, Content: "hello"},
			{ID: "m2", Ord: 2, Role: api.MessageRoleAssistant, Content: "reply", PromptCacheBreakpoint: api.PromptCacheTierHistory},
		},
		Provenance: &modelcall.PromptProvenance{DispatchSeq: 3, AttemptID: "fg-3"},
	}
	obs3 := tracker.note(fgScope, req3, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1200, CacheReadInputTokens: 1000, CacheCreationInputTokens: 200}, t0.Add(6*time.Second), t0.Add(7*time.Second), false)
	testutil.FailErr(t, "validate foreground after refresh and late response", ValidateBreakLedger(obs3))
	if obs3.UnattributedEdits != 0 {
		t.Fatalf("refresh or late response corrupted foreground baseline: %+v", obs3.SemanticChanges)
	}
}

func TestSystemPreambleWithProvenancePreservesMergedSources(t *testing.T) {
	msgs := []api.Message{
		{ID: "sys0", Role: api.MessageRoleSystem, Content: "base"},
		{ID: "sys1", Role: api.MessageRoleSystem, Content: "policy", PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{ID: "t1", Ord: 1, Role: api.MessageRoleTool, Content: "tool-out"},
		{ID: "sys2", Role: api.MessageRoleSystem, Content: "folded-note"},
	}
	out, origins := SystemPreambleWithProvenance(msgs)
	if len(out) != 2 || len(origins) != 2 {
		t.Fatalf("len(out)=%d len(origins)=%d, want 2", len(out), len(origins))
	}
	if len(origins[0]) != 2 || origins[0][0] != 0 || origins[0][1] != 1 {
		t.Fatalf("merged preamble origins = %v, want [0 1]", origins[0])
	}
	if len(origins[1]) != 2 || origins[1][0] != 2 || origins[1][1] != 3 {
		t.Fatalf("folded tool+system origins = %v, want [2 3]", origins[1])
	}
}

func TestPartialReceiptAndModeLabelDoNotAuthorizeHistoryEdit(t *testing.T) {
	entry := modelcall.PromptSourceEntry{
		SourceID:   "history:span",
		Tier:       modelcall.PromptSourceTierHistory,
		OrdFrom:    1,
		OrdThrough: 10,
	}
	partial := modelcall.PromptChangeReceipt{
		Kind:       modelcall.ReceiptSummaryPublished,
		Tier:       modelcall.PromptSourceTierHistory,
		OrdFrom:    1,
		OrdThrough: 5,
	}
	modeOnly := modelcall.PromptChangeReceipt{
		Kind:   modelcall.ReceiptSummaryPublished,
		Tier:   modelcall.PromptSourceTierHistory,
		Reason: "compact_mode",
	}
	if partial.Covers(entry) || !partial.PartiallyCovers(entry) {
		t.Fatal("partial interval receipt must not cover full 1..10 entry")
	}
	if modeOnly.Covers(entry) {
		t.Fatal("unscoped mode-only receipt must authorize nothing")
	}
	ch := classifyChangedEntry(entry, []modelcall.PromptChangeReceipt{partial, modeOnly})
	if !ch.Unattributed || !ch.PartialReceipt || ch.Cause != observability.BreakCauseHostEdit {
		t.Fatalf("expected residual partial-receipt host_edit, got %+v", ch)
	}

	// Verify JSON encoding of observation emits digests, never raw private names.
	raw, err := json.Marshal(observability.PromptCacheObservation{
		SemanticChanges: []observability.PromptCacheSemanticChange{{
			Tier:         "tools",
			SourceID:     "tool:private-secret-tool",
			SourceDigest: shortSourceDigest("tool:private-secret-tool"),
			Cause:        observability.BreakCauseHostEdit,
		}},
	})
	testutil.FailErr(t, "marshal observation", err)
	if strings.Contains(string(raw), "private-secret-tool") {
		t.Fatalf("observation JSON leaked raw source ID: %s", raw)
	}
}

func TestBreakLedgerPerTTLBillingConservation(t *testing.T) {
	policy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}
	usage := modelcall.TokenUsage{
		Present:                    true,
		PromptTokens:               200,
		CacheReadInputTokens:       100,
		CacheCreationInputTokens:   100,
		CacheCreation1HInputTokens: 30,
	}

	// Cold initial write: 100 total = 30 at write_1h + 70 at write_5m.
	_, writes, _ := evaluateBreakLedger(breakBaseline{}, false, nil, nil, nil, policy, "ns1", false, false, false, usage)
	if len(writes) != 2 ||
		writes[0].BillingBucket != billingBucket1H || writes[0].Tokens != 30 ||
		writes[1].BillingBucket != billingBucket5M || writes[1].Tokens != 70 {
		t.Fatalf("mixed TTL initial writes = %+v, want 30@write_1h + 70@write_5m", writes)
	}
	obs := observability.PromptCacheObservation{
		UsageReported:   true,
		InputTokens:     200,
		ReadTokens:      100,
		WrittenTokens:   100,
		Written1HTokens: 30,
		PhysicalWrites:  writes,
	}
	testutil.FailErr(t, "validate mixed TTL conservation", ValidateBreakLedger(obs))

	// Refresh miss and namespace change also conserve 30@1h + 70@5m.
	base := newBreakBaseline([]modelcall.PromptSourceEntry{{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, ContentDigest: digestOf("s")}}, nil, "ns1", [32]byte{})
	_, refWrites, _ := evaluateBreakLedger(base, true, []modelcall.PromptSourceEntry{{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, ContentDigest: digestOf("s")}}, nil, nil, policy, "ns1", false, true, false, usage)
	if len(refWrites) != 2 || refWrites[0].Tokens != 30 || refWrites[1].Tokens != 70 || refWrites[0].Cause != observability.BreakCauseRefreshMiss {
		t.Fatalf("refresh TTL writes = %+v", refWrites)
	}
	_, nsWrites, _ := evaluateBreakLedger(base, true, []modelcall.PromptSourceEntry{{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, ContentDigest: digestOf("s")}}, nil, nil, policy, "ns2", false, false, false, usage)
	if len(nsWrites) != 2 || nsWrites[0].Tokens != 30 || nsWrites[1].Tokens != 70 || nsWrites[0].Cause != observability.BreakCauseNamespaceChange {
		t.Fatalf("namespace TTL writes = %+v", nsWrites)
	}

	// Absent tier data (uncached policy, 0 1h tokens) uses billingBucketUnknown.
	_, unkWrites, _ := evaluateBreakLedger(breakBaseline{}, false, nil, nil, nil, providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheNone}, "ns1", false, false, false, modelcall.TokenUsage{
		Present:                  true,
		PromptTokens:             100,
		CacheCreationInputTokens: 100,
	})
	if len(unkWrites) != 1 || unkWrites[0].BillingBucket != billingBucketUnknown || unkWrites[0].Tokens != 100 {
		t.Fatalf("unknown tier writes = %+v", unkWrites)
	}
}

func TestBreakLedgerWirePositionOrderingExcludesReadPrefixAndIsReceiptOrderIndependent(t *testing.T) {
	policy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}
	// Long unchanged read prefix: sys (pos 0, 50000 bytes) + m1 (pos 1, 40000 bytes).
	// Mid-tier change at m2 (pos 2, 100 bytes), unchanged m3 (pos 3, 200 bytes),
	// simultaneous later change at m4 (pos 4, 8000 bytes with different bytes/token).
	baseEntries := []modelcall.PromptSourceEntry{
		{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, ContentDigest: digestOf("sys"), ByteLen: 50000, MessageIndex: 0},
		{SourceID: "history:m1", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 1, ContentDigest: digestOf("m1"), ByteLen: 40000, MessageIndex: 1},
		{SourceID: "history:m2", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 2, OrdThrough: 2, ContentDigest: digestOf("m2-v1"), ByteLen: 100, MessageIndex: 2},
		{SourceID: "history:m3", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 3, OrdThrough: 3, ContentDigest: digestOf("m3"), ByteLen: 200, MessageIndex: 3},
		{SourceID: "history:m4", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 4, OrdThrough: 4, ContentDigest: digestOf("m4-v1"), ByteLen: 8000, MessageIndex: 4},
	}
	curEntries := append([]modelcall.PromptSourceEntry(nil), baseEntries...)
	curEntries[2].ContentDigest = digestOf("m2-v2")
	curEntries[4].ContentDigest = digestOf("m4-v2")

	wireBlocks := []modelcall.WireBlockProvenance{
		{Section: modelcall.ModelInputSystem, BlockIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "standing:sys"}}},
		{Section: modelcall.ModelInputMessage, MessageIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m1"}}},
		{Section: modelcall.ModelInputMessage, MessageIndex: 1, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m2"}}},
		{Section: modelcall.ModelInputMessage, MessageIndex: 2, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m3"}}},
		{Section: modelcall.ModelInputMessage, MessageIndex: 3, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m4"}}},
	}
	receiptsFwd := []modelcall.PromptChangeReceipt{
		{Kind: modelcall.ReceiptToolBodyProjected, Tier: modelcall.PromptSourceTierHistory, OrdFrom: 2, OrdThrough: 2, Reason: "fit_m2"},
		{Kind: modelcall.ReceiptToolBodyProjected, Tier: modelcall.PromptSourceTierHistory, OrdFrom: 4, OrdThrough: 4, Reason: "fit_m4"},
	}
	receiptsRev := []modelcall.PromptChangeReceipt{receiptsFwd[1], receiptsFwd[0]}
	usage := modelcall.TokenUsage{Present: true, PromptTokens: 10000, CacheReadInputTokens: 9000, CacheCreationInputTokens: 1000}
	base := newBreakBaseline(baseEntries, wireBlocks, "ns1", [32]byte{})

	chFwd, wrFwd, _ := evaluateBreakLedger(base, true, curEntries, receiptsFwd, wireBlocks, policy, "ns1", false, false, false, usage)
	chRev, wrRev, _ := evaluateBreakLedger(base, true, curEntries, receiptsRev, wireBlocks, policy, "ns1", false, false, false, usage)

	if len(chFwd) != 2 || chFwd[0].SourceID != "history:m2" || chFwd[1].SourceID != "history:m4" {
		t.Fatalf("changes not ordered by final wire position: %+v", chFwd)
	}
	if len(wrFwd) != 1 ||
		wrFwd[0].BoundaryID != "history:m2" ||
		wrFwd[0].BoundaryPosition != 2 ||
		wrFwd[0].Tokens != 1000 ||
		wrFwd[0].AttributionBasis != attributionBasisProviderTotal ||
		wrFwd[0].ModeledBoundaryBytes != 100 ||
		wrFwd[0].ModeledDownstreamBytes != 200 ||
		wrFwd[0].DownstreamUnchangedBlocks != 1 {
		t.Fatalf("read prefix leaked or wrong boundary attribution: %+v", wrFwd)
	}

	rawFwd, err := json.Marshal(struct {
		C []observability.PromptCacheSemanticChange
		W []observability.PromptCachePhysicalWrite
	}{chFwd, wrFwd})
	testutil.FailErr(t, "marshal forward", err)
	rawRev, err := json.Marshal(struct {
		C []observability.PromptCacheSemanticChange
		W []observability.PromptCachePhysicalWrite
	}{chRev, wrRev})
	testutil.FailErr(t, "marshal reverse", err)
	if string(rawFwd) != string(rawRev) {
		t.Fatalf("reversing receipt order changed attribution:\nfwd=%s\nrev=%s", rawFwd, rawRev)
	}
}

func TestBreakLedgerUnmarkedSuffixBeyondLastCheckpointNotCountedAsRewrite(t *testing.T) {
	policy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}
	baseEntries := []modelcall.PromptSourceEntry{
		{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, ContentDigest: digestOf("sys"), ByteLen: 500, MessageIndex: 0, CacheBreakpoint: api.PromptCacheTierStanding},
		{SourceID: "history:m1", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 1, ContentDigest: digestOf("m1-v1"), ByteLen: 120, MessageIndex: 1},
		{SourceID: "history:m2", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 2, OrdThrough: 2, ContentDigest: digestOf("m2"), ByteLen: 200, MessageIndex: 2, CacheBreakpoint: api.PromptCacheTierHistory},
		// Unmarked history suffix beyond the last written checkpoint (ordinary uncached input).
		{SourceID: "history:m3", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 3, OrdThrough: 3, ContentDigest: digestOf("m3"), ByteLen: 9000, MessageIndex: 3},
	}
	curEntries := append([]modelcall.PromptSourceEntry(nil), baseEntries...)
	curEntries[1].ContentDigest = digestOf("m1-v2")
	receipts := []modelcall.PromptChangeReceipt{
		{Kind: modelcall.ReceiptToolBodyProjected, Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 1, Reason: "fit"},
	}
	usage := modelcall.TokenUsage{Present: true, PromptTokens: 3000, CacheReadInputTokens: 500, CacheCreationInputTokens: 320}
	base := newBreakBaseline(baseEntries, nil, "ns1", [32]byte{})

	_, writes, _ := evaluateBreakLedger(base, true, curEntries, receipts, nil, policy, "ns1", false, false, false, usage)
	if len(writes) != 1 ||
		writes[0].ModeledBoundaryBytes != 120 ||
		writes[0].ModeledDownstreamBytes != 200 ||
		writes[0].DownstreamUnchangedBlocks != 1 {
		t.Fatalf("unmarked suffix beyond last checkpoint leaked into rewrite bytes: %+v", writes)
	}
}

func TestBreakLedgerDetectsSwappedSurvivorsDuplicateIDsAndWireRepDrift(t *testing.T) {
	policy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}
	usage := modelcall.TokenUsage{Present: true, PromptTokens: 1000, CacheReadInputTokens: 400, CacheCreationInputTokens: 600}

	baseEntries := []modelcall.PromptSourceEntry{
		{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, ContentDigest: digestOf("sys"), ByteLen: 100, MessageIndex: 0},
		{SourceID: "history:m1", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 1, Lineage: "gen:0", ContentDigest: digestOf("m1"), ByteLen: 100, MessageIndex: 1},
		{SourceID: "history:m2", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 2, OrdThrough: 2, Lineage: "gen:0", ContentDigest: digestOf("m2"), ByteLen: 100, MessageIndex: 2},
		{SourceID: "history:m3", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 3, OrdThrough: 3, Lineage: "gen:0", ContentDigest: digestOf("m3"), ByteLen: 100, MessageIndex: 3},
	}
	baseBlocks := []modelcall.WireBlockProvenance{
		{Section: modelcall.ModelInputSystem, BlockIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "standing:sys"}}},
		{Section: modelcall.ModelInputMessage, MessageIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m1"}}},
		{Section: modelcall.ModelInputMessage, MessageIndex: 1, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m2"}}},
		{Section: modelcall.ModelInputMessage, MessageIndex: 2, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m3"}}},
	}
	base := newBreakBaseline(baseEntries, baseBlocks, "ns1", [32]byte{})

	t.Run("swapping two unchanged survivors alongside scoped publication is flagged", func(t *testing.T) {
		curEntries := []modelcall.PromptSourceEntry{
			baseEntries[0],
			{SourceID: "history:summary:s1", Tier: modelcall.PromptSourceTierHistory, ContentDigest: digestOf("sum1"), ByteLen: 80, MessageIndex: 1},
			// m3 and m2 swapped with unchanged individual digests!
			baseEntries[3],
			baseEntries[2],
		}
		curEntries[2].MessageIndex = 2
		curEntries[3].MessageIndex = 3
		receipts := []modelcall.PromptChangeReceipt{
			{Kind: modelcall.ReceiptSummaryPublished, Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 1, Reason: "view_changed"},
			{Kind: modelcall.ReceiptSummaryPublished, Tier: modelcall.PromptSourceTierHistory, SourceID: "history:summary:s1", Reason: "view_changed"},
		}
		changes, _, unattributed := evaluateBreakLedger(base, true, curEntries, receipts, nil, policy, "ns1", false, false, false, usage)
		if unattributed == 0 {
			t.Fatalf("swapped survivors m3/m2 were not flagged: %+v", changes)
		}
		foundReorder := false
		for _, ch := range changes {
			if ch.SourceID == "history:m2" && ch.Unattributed && ch.ReceiptReason == "reordered_survivor" {
				foundReorder = true
			}
		}
		if !foundReorder {
			t.Fatalf("expected reordered_survivor on history:m2, got %+v", changes)
		}
	})

	t.Run("positive append shifts indices without reordering survivors", func(t *testing.T) {
		curEntries := append(append([]modelcall.PromptSourceEntry(nil), baseEntries...), modelcall.PromptSourceEntry{
			SourceID: "history:m4", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 4, OrdThrough: 4, Lineage: "gen:0", ContentDigest: digestOf("m4"), ByteLen: 100, MessageIndex: 4,
		})
		changes, _, unattributed := evaluateBreakLedger(base, true, curEntries, nil, baseBlocks, policy, "ns1", false, false, false, usage)
		if unattributed != 0 || len(changes) != 1 || changes[0].Cause != observability.BreakCauseLawfulAppend {
			t.Fatalf("positive append should have 0 unattributed edits, got unattributed=%d changes=%+v", unattributed, changes)
		}
	})

	t.Run("duplicate SourceID is explicitly flagged instead of silent map overwrite", func(t *testing.T) {
		curEntries := append(append([]modelcall.PromptSourceEntry(nil), baseEntries...), baseEntries[2])
		changes, _, unattributed := evaluateBreakLedger(base, true, curEntries, nil, nil, policy, "ns1", false, false, false, usage)
		if unattributed == 0 {
			t.Fatalf("duplicate SourceID was silently ignored: %+v", changes)
		}
		foundDup := false
		for _, ch := range changes {
			if ch.SourceID == "history:m2" && ch.Unattributed && ch.ReceiptReason == "duplicate_source_id" {
				foundDup = true
			}
		}
		if !foundDup {
			t.Fatalf("expected duplicate_source_id on history:m2, got %+v", changes)
		}
	})

	t.Run("merged or split adapter wire-representation drift is detected even with unchanged host digest", func(t *testing.T) {
		// m2 splits into 2 wire parts (PartCount=2) without changing host ContentDigest.
		splitBlocks := []modelcall.WireBlockProvenance{
			{Section: modelcall.ModelInputSystem, BlockIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "standing:sys"}}},
			{Section: modelcall.ModelInputMessage, MessageIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m1"}}},
			{Section: modelcall.ModelInputMessage, MessageIndex: 1, BlockIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m2", PartIndex: 0, PartCount: 2}}},
			{Section: modelcall.ModelInputMessage, MessageIndex: 1, BlockIndex: 1, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m2", PartIndex: 1, PartCount: 2}}},
			{Section: modelcall.ModelInputMessage, MessageIndex: 2, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m3"}}},
		}
		changes, _, unattributed := evaluateBreakLedger(base, true, baseEntries, nil, splitBlocks, policy, "ns1", false, false, false, usage)
		if unattributed == 0 {
			t.Fatalf("adapter wire-representation split drift on history:m2 was not detected: %+v", changes)
		}
	})
}

func TestPhysicalAttributionIgnoresChangesBeyondCheckpointAndEarlierTTLBins(t *testing.T) {
	digest := func(s string) [32]byte { return sha256.Sum256([]byte(s)) }
	policy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	baseEntries := []modelcall.PromptSourceEntry{
		{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", ContentDigest: digest("sys"), ByteLen: 400, MessageIndex: 0, CacheBreakpoint: api.PromptCacheTierStanding},
		{SourceID: "history:m1", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", OrdFrom: 1, OrdThrough: 1, ContentDigest: digest("m1"), ByteLen: 200, MessageIndex: 1},
		{SourceID: "history:m2", Tier: modelcall.PromptSourceTierHistory, RowKind: "assistant", OrdFrom: 2, OrdThrough: 2, ContentDigest: digest("m2"), ByteLen: 200, MessageIndex: 2, CacheBreakpoint: api.PromptCacheTierHistory},
		{SourceID: "history:unmarked", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", OrdFrom: 3, OrdThrough: 3, ContentDigest: digest("u1"), ByteLen: 150, MessageIndex: 3},
	}
	baseBlocks := []modelcall.WireBlockProvenance{
		{Section: modelcall.ModelInputSystem, BlockIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "standing:sys"}}},
		{Section: modelcall.ModelInputMessage, MessageIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m1"}}},
		{Section: modelcall.ModelInputMessage, MessageIndex: 1, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:m2"}}},
		{Section: modelcall.ModelInputMessage, MessageIndex: 2, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:unmarked"}}},
	}
	base := newBreakBaseline(baseEntries, baseBlocks, "ns1", digest("ctrl"))

	// Unmarked suffix changes after the last written checkpoint (pos 2 -> unmarked at pos 3).
	suffixChanged := append([]modelcall.PromptSourceEntry(nil), baseEntries...)
	suffixChanged[3].ContentDigest = digest("u2-changed")

	usage := modelcall.TokenUsage{
		Present:                    true,
		PromptTokens:               1000,
		CacheCreationInputTokens:   800,
		CacheCreation1HInputTokens: 500,
	}

	t.Run("expired prefix plus changed unmarked suffix attributes writes to expiry, not suffix", func(t *testing.T) {
		changes, writes, _ := evaluateBreakLedger(base, true, suffixChanged, nil, baseBlocks, policy, "ns1", false, false, true, usage)
		if len(changes) != 1 || changes[0].SourceID != "history:unmarked" {
			t.Fatalf("semantic change on unmarked suffix must be preserved, got %+v", changes)
		}
		if len(writes) != 2 {
			t.Fatalf("expected 2 per-TTL write bins (1h + 5m), got %+v", writes)
		}
		sum, sum1H := 0, 0
		for _, w := range writes {
			if w.Cause != observability.BreakCauseExpiry {
				t.Fatalf("expired prefix write must be attributed to expiry, not later unmarked suffix: %+v", w)
			}
			if w.BoundaryID != "" {
				t.Fatalf("expired prefix write must not name unmarked suffix as boundary: %+v", w)
			}
			sum += w.Tokens
			if w.BillingBucket == billingBucket1H {
				sum1H += w.Tokens
			}
		}
		if sum != 800 || sum1H != 500 {
			t.Fatalf("token conservation violated: sum=%d (want 800), 1h=%d (want 500)", sum, sum1H)
		}
	})

	t.Run("non-expired unknown miss plus changed unmarked suffix attributes writes to unknown, not suffix", func(t *testing.T) {
		changes, writes, _ := evaluateBreakLedger(base, true, suffixChanged, nil, baseBlocks, policy, "ns1", false, false, false, usage)
		if len(changes) != 1 || changes[0].SourceID != "history:unmarked" {
			t.Fatalf("semantic change on unmarked suffix must be preserved, got %+v", changes)
		}
		sum, sum1H := 0, 0
		for _, w := range writes {
			if w.Cause != observability.BreakCauseUnknown {
				t.Fatalf("non-expired unknown miss must be attributed to unknown, not later unmarked suffix: %+v", w)
			}
			if w.BoundaryID != "" {
				t.Fatalf("unknown miss must not name unmarked suffix as boundary: %+v", w)
			}
			sum += w.Tokens
			if w.BillingBucket == billingBucket1H {
				sum1H += w.Tokens
			}
		}
		if sum != 800 || sum1H != 500 {
			t.Fatalf("token conservation violated: sum=%d (want 800), 1h=%d (want 500)", sum, sum1H)
		}
	})

	t.Run("ordered per-TTL bins cannot charge earlier 1h standing checkpoint to later history edit", func(t *testing.T) {
		histEdited := append([]modelcall.PromptSourceEntry(nil), baseEntries...)
		histEdited[1].ContentDigest = digest("m1-edited")
		changes, writes, _ := evaluateBreakLedger(base, true, histEdited, nil, baseBlocks, policy, "ns1", false, false, false, usage)
		if len(changes) != 1 || changes[0].SourceID != "history:m1" {
			t.Fatalf("expected semantic change on history:m1, got %+v", changes)
		}
		if len(writes) != 2 {
			t.Fatalf("expected 2 per-TTL bins, got %+v", writes)
		}
		var w1h, w5m observability.PromptCachePhysicalWrite
		for _, w := range writes {
			switch w.BillingBucket {
			case billingBucket1H:
				w1h = w
			case billingBucket5M:
				w5m = w
			}
		}
		if w1h.Tokens != 500 || w1h.Cause != observability.BreakCauseUnknown || w1h.BoundaryID != "" {
			t.Fatalf("earlier 1h standing checkpoint must not be charged to later history:m1 edit: %+v", w1h)
		}
		if w5m.Tokens != 300 || w5m.Cause != observability.BreakCauseHostEdit || w5m.BoundaryID != "history:m1" {
			t.Fatalf("5m history checkpoint must be charged to history:m1 edit: %+v", w5m)
		}
	})
}

func TestPromptCacheLedgerDispatchBoundStandingTransitions(t *testing.T) {
	ledger := NewPromptCacheLedger()
	scope := observability.PromptCacheScope{
		SessionID:  "standing-lineage",
		AgentID:    "coordinator",
		ProviderID: "anthropic",
		Model:      "claude-sonnet-4-6",
		Purpose:    "coordinator",
	}
	policy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}
	usage := modelcall.TokenUsage{Present: true, PromptTokens: 400, CacheCreationInputTokens: 200}
	now := time.Now().UTC()

	buildReq := func(sys, proc, extra string, state modelcall.StandingState, extraReceipts ...modelcall.PromptChangeReceipt) modelcall.CompletionRequest {
		msgs := []api.Message{{Role: api.MessageRoleSystem, Content: sys, PromptCacheBreakpoint: api.PromptCacheTierStanding}}
		if proc != "" {
			msgs[0].PromptCacheBreakpoint = api.PromptCacheTierNone
			msgs = append(msgs, api.Message{
				ID:                    modelcall.StandingToolProceduresMessageID,
				Role:                  api.MessageRoleSystem,
				Content:               proc,
				PromptCacheBreakpoint: api.PromptCacheTierStanding,
			})
		}
		if extra != "" {
			msgs = append(msgs, api.Message{
				ID:                    "unrelated",
				Role:                  api.MessageRoleSystem,
				Content:               extra,
				PromptCacheBreakpoint: api.PromptCacheTierStanding,
			})
		}
		msgs = append(msgs, api.Message{ID: "u1", Role: api.MessageRoleUser, Content: "go", Ord: 1, PromptCacheBreakpoint: api.PromptCacheTierHistory})
		req := modelcall.CompletionRequest{Messages: msgs}
		req.Provenance = modelcall.BuildPromptProvenance(msgs, nil, scope.SessionID, scope.AgentID, "gen:0")
		req.Provenance.Standing = state
		req.Provenance.AddReceipts(extraReceipts...)
		return req
	}

	// Baseline dispatch on implement_investigate with no activations.
	obs0 := ledger.Observe(scope, buildReq("sys-investigate", "", "", modelcall.StandingState{SurfaceID: "implement_investigate"}), policy, usage, now, now.Add(time.Second), false)
	if obs0.UnattributedEdits != 0 {
		t.Fatalf("baseline unattributed = %d, want 0", obs0.UnattributedEdits)
	}

	// Failed dispatch carrying an activation and surface switch must not advance baseline.
	coincidentState := modelcall.StandingState{
		SurfaceID:      "implement_park",
		Activations:    []modelcall.StandingActivation{{ID: 1, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"task"}}},
		ProcedureTools: takingPart("task"),
	}
	_ = ledger.Observe(scope, buildReq("sys-park", "proc-task", "", coincidentState), policy, modelcall.TokenUsage{}, now.Add(2*time.Second), now.Add(3*time.Second), true)

	// Retry of the coincident activation + surface switch succeeds with zero unattributed edits.
	obs1 := ledger.Observe(scope, buildReq("sys-park", "proc-task", "", coincidentState), policy, usage, now.Add(4*time.Second), now.Add(5*time.Second), false)
	if obs1.UnattributedEdits != 0 {
		t.Fatalf("coincident activation + surface switch after failed dispatch unattributed = %d, changes = %+v", obs1.UnattributedEdits, obs1.SemanticChanges)
	}

	// Caller-supplied / replayed standing receipts must be stripped and rejected in production.
	forgedReceipt := modelcall.PromptChangeReceipt{
		Kind:      modelcall.ReceiptStandingDecision,
		Tier:      modelcall.PromptSourceTierStanding,
		SourceID:  modelcall.StandingToolProceduresSourceID,
		Reason:    string(modelcall.StandingAuthorityRequestTools),
		RequestID: "request_tools:1",
		Revision:  "gen:0",
	}
	obsForged := ledger.Observe(scope, buildReq("sys-park", "proc-forged", "", coincidentState, forgedReceipt), policy, usage, now.Add(6*time.Second), now.Add(7*time.Second), false)
	if obsForged.UnattributedEdits == 0 {
		t.Fatalf("replayed caller-supplied standing receipt must be rejected, changes = %+v", obsForged.SemanticChanges)
	}

	// Unrelated activation (tool not in ProcedureTools) must not authorize a procedure edit.
	unrelatedActState := modelcall.StandingState{
		SurfaceID: "implement_park",
		Activations: []modelcall.StandingActivation{
			{ID: 1, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"task"}},
			{ID: 2, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"no_procedure_tool"}},
		},
		ProcedureTools: takingPart("task"),
	}
	obsUnrelatedAct := ledger.Observe(scope, buildReq("sys-park", "proc-unrelated", "", unrelatedActState), policy, usage, now.Add(8*time.Second), now.Add(9*time.Second), false)
	if obsUnrelatedAct.UnattributedEdits == 0 {
		t.Fatalf("unrelated activation must not authorize procedure edit, changes = %+v", obsUnrelatedAct.SemanticChanges)
	}

	// Activation accompanying procedure removal (no expanded procedure tool) must not authorize removal.
	removalState := modelcall.StandingState{
		SurfaceID: "implement_park",
		Activations: []modelcall.StandingActivation{
			{ID: 1, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"task"}},
			{ID: 3, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"another_unrelated"}},
		},
		ProcedureTools: takingPart(),
	}
	obsRemoval := ledger.Observe(scope, buildReq("sys-park", "", "", removalState), policy, usage, now.Add(10*time.Second), now.Add(11*time.Second), false)
	if obsRemoval.UnattributedEdits == 0 {
		t.Fatalf("unrelated activation accompanying procedure removal must be rejected, changes = %+v", obsRemoval.SemanticChanges)
	}

	// Unknown standing authority and absent request_tools RequestID must fail closed in evaluateBreakLedger.
	baseEntry := modelcall.PromptSourceEntry{SourceID: modelcall.StandingToolProceduresSourceID, Tier: modelcall.PromptSourceTierStanding, ContentDigest: digestOf("proc-v1"), Revision: "gen:0"}
	nextEntry := modelcall.PromptSourceEntry{SourceID: modelcall.StandingToolProceduresSourceID, Tier: modelcall.PromptSourceTierStanding, ContentDigest: digestOf("proc-v2"), Revision: "gen:0"}
	base := newBreakBaseline([]modelcall.PromptSourceEntry{baseEntry}, nil, "ns", [sha256.Size]byte{})
	for _, tc := range []struct {
		name    string
		receipt modelcall.PromptChangeReceipt
	}{
		{"unknown authority", modelcall.PromptChangeReceipt{Kind: modelcall.ReceiptStandingDecision, Tier: modelcall.PromptSourceTierStanding, SourceID: modelcall.StandingToolProceduresSourceID, Reason: "invented_reason", Revision: "gen:0"}},
		{"absent request identity", modelcall.PromptChangeReceipt{Kind: modelcall.ReceiptStandingDecision, Tier: modelcall.PromptSourceTierStanding, SourceID: modelcall.StandingToolProceduresSourceID, Reason: string(modelcall.StandingAuthorityRequestTools), Revision: "gen:0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, unattr := evaluateBreakLedger(base, true, []modelcall.PromptSourceEntry{nextEntry}, []modelcall.PromptChangeReceipt{tc.receipt}, nil, policy, "ns", false, false, false, usage)
			if unattr == 0 {
				t.Fatalf("%s must fail closed with unattributed edit", tc.name)
			}
		})
	}
}

// takingPart is a request in whose procedures exactly these tools take part.
func takingPart(participating ...string) func([]string) []string {
	return func(tools []string) []string {
		return slices.DeleteFunc(slices.Clone(tools), func(tool string) bool { return !slices.Contains(participating, tool) })
	}
}
