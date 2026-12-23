package providerwire

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBreakLedgerReceiptScopeRevisionKindAndReorder(t *testing.T) {
	policy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
	}
	entryA := modelcall.PromptSourceEntry{
		SourceID: "history:row-a", Tier: modelcall.PromptSourceTierHistory,
		RowKind: "tool", OrdFrom: 10, OrdThrough: 20, Revision: "rev-2",
		ContentDigest: sha256.Sum256([]byte("row-a-v1")), ByteLen: 100, MessageIndex: 1,
		CacheBreakpoint: api.PromptCacheTierHistory,
	}
	entryUser := modelcall.PromptSourceEntry{
		SourceID: "history:user-1", Tier: modelcall.PromptSourceTierHistory,
		RowKind: "user", OrdFrom: 5, OrdThrough: 5, Revision: "rev-2",
		ContentDigest: sha256.Sum256([]byte("user-1-v1")), ByteLen: 50, MessageIndex: 0,
	}
	entryB := modelcall.PromptSourceEntry{
		SourceID: "history:row-b", Tier: modelcall.PromptSourceTierHistory,
		RowKind: "assistant", OrdFrom: 21, OrdThrough: 30, Revision: "rev-2",
		ContentDigest: sha256.Sum256([]byte("row-b-v1")), ByteLen: 100, MessageIndex: 2,
		CacheBreakpoint: api.PromptCacheTierHistory,
	}
	base := newBreakBaseline([]modelcall.PromptSourceEntry{entryA, entryB}, nil, "ns-1", [sha256.Size]byte{})
	usage := modelcall.TokenUsage{Present: true, PromptTokens: 200, CacheCreationInputTokens: 100}

	t.Run("rejects unknown receipt kind, stale revision, and narrower interval on same ID", func(t *testing.T) {
		editedA := entryA
		editedA.ContentDigest = sha256.Sum256([]byte("row-a-v2"))
		cases := []struct {
			name    string
			receipt modelcall.PromptChangeReceipt
		}{
			{"invalid kind", modelcall.PromptChangeReceipt{Kind: "mode_only_waiver", Tier: modelcall.PromptSourceTierHistory, SourceID: "history:row-a"}},
			{"inapplicable control receipt on history", modelcall.PromptChangeReceipt{Kind: modelcall.ReceiptControlChange, Tier: modelcall.PromptSourceTierHistory, SourceID: "history:row-a", Revision: "rev-2"}},
			{"inapplicable standing receipt on history", modelcall.PromptChangeReceipt{Kind: modelcall.ReceiptStandingDecision, Tier: modelcall.PromptSourceTierHistory, SourceID: "history:row-a", Revision: "rev-2"}},
			{"inapplicable tool receipt on history", modelcall.PromptChangeReceipt{Kind: modelcall.ReceiptToolSurfaceChange, Tier: modelcall.PromptSourceTierHistory, SourceID: "history:row-a", Revision: "rev-2"}},
			{"stale revision", modelcall.PromptChangeReceipt{Kind: modelcall.ReceiptToolBodyProjected, Tier: modelcall.PromptSourceTierHistory, SourceID: "history:row-a", Revision: "rev-1"}},
			{"narrower interval", modelcall.PromptChangeReceipt{Kind: modelcall.ReceiptToolBodyProjected, Tier: modelcall.PromptSourceTierHistory, SourceID: "history:row-a", OrdFrom: 12, OrdThrough: 18}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, _, unattr := evaluateBreakLedger(base, true, []modelcall.PromptSourceEntry{editedA, entryB}, []modelcall.PromptChangeReceipt{tc.receipt}, nil, policy, "ns-1", false, false, false, usage)
				if unattr != 1 {
					t.Fatalf("unattributed=%d, want 1 for %s", unattr, tc.name)
				}
			})
		}
	})

	t.Run("content-only receipt does not hide unauthorized reorder of same ID", func(t *testing.T) {
		editedA := entryA
		editedA.ContentDigest = sha256.Sum256([]byte("row-a-v2"))
		contentReceipt := modelcall.PromptChangeReceipt{
			Kind:     modelcall.ReceiptToolBodyProjected,
			Tier:     modelcall.PromptSourceTierHistory,
			SourceID: "history:row-a",
			Revision: "rev-2",
		}
		// Swap B before A while A also has an authorized content edit.
		changes, _, unattr := evaluateBreakLedger(base, true, []modelcall.PromptSourceEntry{entryB, editedA}, []modelcall.PromptChangeReceipt{contentReceipt}, nil, policy, "ns-1", false, false, false, usage)
		if unattr != 1 {
			t.Fatalf("expected 1 unattributed reorder despite content receipt, got %d (changes=%+v)", unattr, changes)
		}
		foundReorder := false
		for _, ch := range changes {
			if ch.SourceID == "history:row-a" && ch.Unattributed && ch.ReceiptReason == "reordered_survivor" {
				foundReorder = true
			}
		}
		if !foundReorder {
			t.Fatalf("missing unattributed reordered_survivor for history:row-a in %+v", changes)
		}
	})

	t.Run("rejects ReceiptToolBodyProjected on plain user history row with matching ID and tier", func(t *testing.T) {
		userBase := newBreakBaseline([]modelcall.PromptSourceEntry{entryUser}, nil, "ns-1", [sha256.Size]byte{})
		editedUser := entryUser
		editedUser.ContentDigest = sha256.Sum256([]byte("user-1-v2"))
		rcpt := modelcall.PromptChangeReceipt{
			Kind:     modelcall.ReceiptToolBodyProjected,
			Tier:     modelcall.PromptSourceTierHistory,
			SourceID: entryUser.SourceID,
			Revision: "rev-2",
		}
		_, _, unattr := evaluateBreakLedger(userBase, true, []modelcall.PromptSourceEntry{editedUser}, []modelcall.PromptChangeReceipt{rcpt}, nil, policy, "ns-1", false, false, false, usage)
		if unattr != 1 {
			t.Fatalf("expected ReceiptToolBodyProjected to be rejected on user row, got unattributed=%d", unattr)
		}
	})

	t.Run("detects duplicate source IDs on cold dispatch", func(t *testing.T) {
		changes, _, unattr := evaluateBreakLedger(breakBaseline{}, false, []modelcall.PromptSourceEntry{entryA, entryA}, nil, nil, policy, "ns-1", false, false, false, usage)
		if unattr != 1 || len(changes) != 1 || changes[0].ReceiptReason != "duplicate_source_id" {
			t.Fatalf("cold duplicate detection failed: unattr=%d changes=%+v", unattr, changes)
		}
	})
}

func TestBreakLedgerResolvesCapturedWireBlocksAndDetectsAdapterMutation(t *testing.T) {
	var tracker promptCacheHitTracker
	scope := observability.PromptCacheScope{SessionID: "s-wire", ProviderID: "anthropic", Model: "claude-sonnet-4-5"}
	policy := providerprofile.PromptCachePolicy{Mode: providerprofile.PromptCacheExplicitBreakpoints}
	t0 := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)

	makeReq := func(wireJSON string) modelcall.CompletionRequest {
		cap := &modelcall.RequestControlCapture{}
		prov := &modelcall.PromptProvenance{
			Sources: []modelcall.PromptSourceEntry{
				{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", ContentDigest: sha256.Sum256([]byte("sys")), ByteLen: 3, MessageIndex: 0, CacheBreakpoint: api.PromptCacheTierStanding},
				{SourceID: "history:u1", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", OrdFrom: 1, OrdThrough: 1, ContentDigest: sha256.Sum256([]byte("u1")), ByteLen: 2, MessageIndex: 1},
				{SourceID: "history:u2", Tier: modelcall.PromptSourceTierHistory, RowKind: "user", OrdFrom: 2, OrdThrough: 2, ContentDigest: sha256.Sum256([]byte("u2")), ByteLen: 2, MessageIndex: 2, CacheBreakpoint: api.PromptCacheTierHistory},
			},
			CacheNamespace: "ns-anthropic",
		}
		// Simulate adapter cloning provenance onto a by-value req and attaching WireBlocks,
		// while caller retains original req.Provenance with nil WireBlocks!
		adapterReq := modelcall.CompletionRequest{Model: "claude-sonnet-4-5", Provenance: prov.Clone()}
		adapterReq.Provenance.WireBlocks = []modelcall.WireBlockProvenance{
			{Section: modelcall.ModelInputSystem, MessageIndex: -1, BlockIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "standing:sys", Tier: modelcall.PromptSourceTierStanding}}},
			{Section: modelcall.ModelInputMessage, MessageIndex: 0, BlockIndex: 0, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:u1", Tier: modelcall.PromptSourceTierHistory}}},
			{Section: modelcall.ModelInputMessage, MessageIndex: 0, BlockIndex: 1, Sources: []modelcall.PromptSourceSpan{{SourceID: "history:u2", Tier: modelcall.PromptSourceTierHistory}}},
		}
		cap.RecordDispatchWithDialect(adapterReq, modelcall.WireDialectAnthropic, []byte(wireJSON))
		return modelcall.CompletionRequest{
			Model:          "claude-sonnet-4-5",
			Provenance:     prov, // original assembly provenance without WireBlocks
			ControlCapture: cap,
		}
	}

	wire1 := `{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"sys"}],"messages":[{"role":"user","content":[{"type":"text","text":"u1"},{"type":"text","text":"u2"}]}]}`
	wire2 := `{"model":"claude-sonnet-4-5","system":[{"type":"text","text":"sys"}],"messages":[{"role":"user","content":[{"type":"text","text":"u1-mutated-by-adapter"},{"type":"text","text":"u2"}]}]}`

	req1 := makeReq(wire1)
	if got := req1.ControlCapture.Provenance().WireBlocks; len(got) != 3 || got[1].ContentDigest == ([sha256.Size]byte{}) {
		t.Fatalf("expected populated non-zero WireBlock ContentDigest, got %+v", got)
	}
	tracker.note(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 100, CacheCreationInputTokens: 100}, t0, t0.Add(time.Second), false)

	// Host ContentDigest is identical, but adapter mutated coalesced block u1 while leaving neighbor u2 untouched.
	req2 := makeReq(wire2)
	obs := tracker.note(scope, req2, policy, modelcall.TokenUsage{Present: true, PromptTokens: 100, CacheCreationInputTokens: 50, CacheReadInputTokens: 50}, t0.Add(2*time.Second), t0.Add(3*time.Second), false)
	if obs.UnattributedEdits != 1 {
		t.Fatalf("expected exactly 1 unattributed adapter-only mutation on u1 (not neighbor u2), got %d (changes=%+v)", obs.UnattributedEdits, obs.SemanticChanges)
	}
	if len(obs.SemanticChanges) != 1 || obs.SemanticChanges[0].SourceID != "history:u1" {
		t.Fatalf("expected only history:u1 implicated, got %+v", obs.SemanticChanges)
	}

	// Single coalesced wire block with two source spans: editing one fragment must not implicate its unchanged neighbor.
	s1 := modelcall.PromptSourceEntry{SourceID: modelcall.StandingSystemPromptSourceID, Tier: modelcall.PromptSourceTierStanding, RowKind: "system", ContentDigest: sha256.Sum256([]byte("core-v1")), ByteLen: 7}
	s2 := modelcall.PromptSourceEntry{SourceID: "standing:agents", Tier: modelcall.PromptSourceTierStanding, RowKind: "system", ContentDigest: sha256.Sum256([]byte("agents-v1")), ByteLen: 9}
	wb1 := []modelcall.WireBlockProvenance{{
		Section: modelcall.ModelInputSystem, BlockIndex: 0,
		ContentDigest: sha256.Sum256([]byte("core-v1\n\nagents-v1")),
		Sources: []modelcall.PromptSourceSpan{
			{SourceID: modelcall.StandingSystemPromptSourceID, Tier: modelcall.PromptSourceTierStanding, FragmentDigest: sha256.Sum256([]byte("core-v1"))},
			{SourceID: "standing:agents", Tier: modelcall.PromptSourceTierStanding, FragmentDigest: sha256.Sum256([]byte("agents-v1"))},
		},
	}}
	s1Edited := s1
	s1Edited.ContentDigest = sha256.Sum256([]byte("core-v2"))
	wb2 := []modelcall.WireBlockProvenance{{
		Section: modelcall.ModelInputSystem, BlockIndex: 0,
		ContentDigest: sha256.Sum256([]byte("core-v2\n\nagents-v1")),
		Sources: []modelcall.PromptSourceSpan{
			{SourceID: modelcall.StandingSystemPromptSourceID, Tier: modelcall.PromptSourceTierStanding, FragmentDigest: sha256.Sum256([]byte("core-v2"))},
			{SourceID: "standing:agents", Tier: modelcall.PromptSourceTierStanding, FragmentDigest: sha256.Sum256([]byte("agents-v1"))},
		},
	}}
	baseCoalesced := newBreakBaseline([]modelcall.PromptSourceEntry{s1, s2}, wb1, "ns-merged", [sha256.Size]byte{})
	receipt := modelcall.PromptChangeReceipt{Kind: modelcall.ReceiptStandingDecision, Tier: modelcall.PromptSourceTierStanding, SourceID: modelcall.StandingSystemPromptSourceID, Reason: string(modelcall.StandingAuthorityWorkflowSurface)}
	changes, _, unattr := evaluateBreakLedger(baseCoalesced, true, []modelcall.PromptSourceEntry{s1Edited, s2}, []modelcall.PromptChangeReceipt{receipt}, wb2, policy, "ns-merged", false, false, false, modelcall.TokenUsage{Present: true, PromptTokens: 50, CacheCreationInputTokens: 50})
	if unattr != 0 || len(changes) != 1 || changes[0].SourceID != modelcall.StandingSystemPromptSourceID {
		t.Fatalf("coalesced neighbor implicated: unattr=%d changes=%+v", unattr, changes)
	}

	// Single-source system block: adapter-only wire change must be caught even if FragmentDigest is unchanged.
	singleSys1 := []modelcall.WireBlockProvenance{{
		Section: modelcall.ModelInputSystem, BlockIndex: 0,
		ContentDigest: sha256.Sum256([]byte("serialized-v1")),
		Sources:       []modelcall.PromptSourceSpan{{SourceID: modelcall.StandingSystemPromptSourceID, Tier: modelcall.PromptSourceTierStanding, FragmentDigest: sha256.Sum256([]byte("core-v1"))}},
	}}
	singleSys2 := []modelcall.WireBlockProvenance{{
		Section: modelcall.ModelInputSystem, BlockIndex: 0,
		ContentDigest: sha256.Sum256([]byte("serialized-v2-adapter-drift")),
		Sources:       []modelcall.PromptSourceSpan{{SourceID: modelcall.StandingSystemPromptSourceID, Tier: modelcall.PromptSourceTierStanding, FragmentDigest: sha256.Sum256([]byte("core-v1"))}},
	}}
	baseSingle := newBreakBaseline([]modelcall.PromptSourceEntry{s1}, singleSys1, "ns-single", [sha256.Size]byte{})
	chSingle, _, unattrSingle := evaluateBreakLedger(baseSingle, true, []modelcall.PromptSourceEntry{s1}, nil, singleSys2, policy, "ns-single", false, false, false, modelcall.TokenUsage{Present: true, PromptTokens: 50, CacheCreationInputTokens: 50})
	if unattrSingle != 1 || len(chSingle) != 1 || chSingle[0].SourceID != modelcall.StandingSystemPromptSourceID {
		t.Fatalf("single-source adapter system drift missed: unattr=%d changes=%+v", unattrSingle, chSingle)
	}

	// Merged multi-source block with unexplained wire drift while both fragments are unchanged.
	wbDrift := []modelcall.WireBlockProvenance{{
		Section: modelcall.ModelInputSystem, BlockIndex: 0,
		ContentDigest: sha256.Sum256([]byte("core-v1\n\nINJECTED\n\nagents-v1")),
		Sources: []modelcall.PromptSourceSpan{
			{SourceID: modelcall.StandingSystemPromptSourceID, Tier: modelcall.PromptSourceTierStanding, FragmentDigest: sha256.Sum256([]byte("core-v1"))},
			{SourceID: "standing:agents", Tier: modelcall.PromptSourceTierStanding, FragmentDigest: sha256.Sum256([]byte("agents-v1"))},
		},
	}}
	chDrift, _, unattrDrift := evaluateBreakLedger(baseCoalesced, true, []modelcall.PromptSourceEntry{s1, s2}, nil, wbDrift, policy, "ns-merged", false, false, false, modelcall.TokenUsage{Present: true, PromptTokens: 50, CacheCreationInputTokens: 50})
	if unattrDrift != 1 || len(chDrift) != 1 || chDrift[0].ReceiptReason != "adapter_merged_block_drift" {
		t.Fatalf("merged-block unexplained wire drift missed: unattr=%d changes=%+v", unattrDrift, chDrift)
	}

	// Simultaneous authorized A edit + unexplained serialized B mutation on merged block:
	// ExpectedMergedDigest catches the serialized drift even though constituent A changed legally!
	wbSimul := []modelcall.WireBlockProvenance{{
		Section:              modelcall.ModelInputSystem,
		BlockIndex:           0,
		ContentDigest:        sha256.Sum256([]byte("core-v2\n\nagents-MUTATED-BY-ADAPTER")),
		ExpectedMergedDigest: sha256.Sum256([]byte("core-v2\n\nagents-v1")),
		Sources: []modelcall.PromptSourceSpan{
			{SourceID: "standing:core", Tier: modelcall.PromptSourceTierStanding, FragmentDigest: sha256.Sum256([]byte("core-v2"))},
			{SourceID: "standing:agents", Tier: modelcall.PromptSourceTierStanding, FragmentDigest: sha256.Sum256([]byte("agents-v1"))},
		},
	}}
	chSimul, _, unattrSimul := evaluateBreakLedger(baseCoalesced, true, []modelcall.PromptSourceEntry{s1Edited, s2}, []modelcall.PromptChangeReceipt{receipt}, wbSimul, policy, "ns-merged", false, false, false, modelcall.TokenUsage{Present: true, PromptTokens: 50, CacheCreationInputTokens: 50})
	if unattrSimul != 1 {
		t.Fatalf("simultaneous authorized A + unexplained serialized B drift missed: unattr=%d changes=%+v", unattrSimul, chSimul)
	}

	// Stale gen:0 summary receipt must NOT authorize a gen:0 -> gen:1 removal!
	staleBase := newBreakBaseline([]modelcall.PromptSourceEntry{
		{SourceID: "history:m1", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 1, Revision: "gen:0", ContentDigest: sha256.Sum256([]byte("r1"))},
		{SourceID: "history:m2", Tier: modelcall.PromptSourceTierHistory, OrdFrom: 2, OrdThrough: 2, Revision: "gen:0", ContentDigest: sha256.Sum256([]byte("r2"))},
	}, nil, "ns-gen", [sha256.Size]byte{})
	staleCur := []modelcall.PromptSourceEntry{
		{SourceID: "history:summary:s1", Tier: modelcall.PromptSourceTierHistory, Revision: "gen:1", ContentDigest: sha256.Sum256([]byte("sum1"))},
	}
	staleReceipts := []modelcall.PromptChangeReceipt{
		{Kind: modelcall.ReceiptSummaryPublished, Tier: modelcall.PromptSourceTierHistory, OrdFrom: 1, OrdThrough: 2, Revision: "gen:0"},
		{Kind: modelcall.ReceiptSummaryPublished, Tier: modelcall.PromptSourceTierHistory, SourceID: "history:summary:s1", Revision: "gen:1"},
	}
	_, _, unattrStale := evaluateBreakLedger(staleBase, true, staleCur, staleReceipts, nil, policy, "ns-gen", false, false, false, modelcall.TokenUsage{Present: true, PromptTokens: 50, CacheCreationInputTokens: 50})
	if unattrStale != 2 {
		t.Fatalf("stale gen:0 receipt must not authorize gen:1 removal of m1/m2, got unattributed=%d", unattrStale)
	}
}
