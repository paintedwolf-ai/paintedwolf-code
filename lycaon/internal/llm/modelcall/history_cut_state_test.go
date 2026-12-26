package modelcall

import (
	"crypto/sha256"
	"testing"
)

func digestForTest(s string) [sha256.Size]byte {
	return sha256.Sum256([]byte(s))
}

func hasTestReceiptKind(rs []PromptChangeReceipt, k PromptChangeReceiptKind) bool {
	for _, r := range rs {
		if r.Kind == k {
			return true
		}
	}
	return false
}

func TestHistoryCutStateColdAndRebuildTransitions(t *testing.T) {
	// Absent state returns empty facts and nil receipts.
	var empty HistoryCutState
	if f, r := empty.Transition(HistoryCutState{}, false); f.Change != "" || len(r) != 0 {
		t.Fatalf("absent state returned change=%q receipts=%+v", f.Change, r)
	}

	baseKey := HistoryCutKey{Generation: 0, Provider: "anthropic", Model: "claude-sonnet", Window: 131072, Hard: 118000, Target: 90000}

	// Cold baseline with active cuts emits state_rebuilt + cutoff advances + notices.
	cold := HistoryCutState{
		Present:                     true,
		Key:                         baseKey,
		Authority:                   "recall=false",
		TailOrd:                     5,
		WorkingSetOrd:               6,
		FitOrd:                      7,
		BodiesOrd:                   4,
		TailLimitingDimension:       "rows",
		WorkingSetLimitingDimension: "tokens",
		FitOmissions:                []HistoryOmissionInterval{{From: 1, Through: 2}},
		Omissions:                   []HistoryOmissionInterval{{From: 1, Through: 4}},
		Notices: []HistoryCoverageNoticeState{{
			SourceID: "history:host-history-coverage",
			From:     1,
			Through:  4,
			Digest:   digestForTest("notice-1-4"),
		}},
		RetainedDigests: map[int64][sha256.Size]byte{
			3: digestForTest("intent-3"),
			7: digestForTest("row-7"),
			8: digestForTest("row-8"),
		},
		LastRetainedOrd: 8,
		MaxCanonicalOrd: 8,
	}
	cloned := cold.Clone()
	cloned.RetainedDigests[99] = digestForTest("mutated")
	if _, leaked := cold.RetainedDigests[99]; leaked {
		t.Fatal("Clone shared RetainedDigests map")
	}

	coldFacts, coldReceipts := cold.Transition(HistoryCutState{}, false)
	if coldFacts.Change != HistoryCutChangeRebuilt || coldFacts.LimitingDimension != HistoryCutLimitTokens {
		t.Fatalf("cold facts = %+v", coldFacts)
	}
	for _, want := range []PromptChangeReceiptKind{
		ReceiptStateRebuilt,
		ReceiptToolBodyProjected,
		ReceiptFitCutoffAdvanced,
		ReceiptWorkingSetAdvanced,
		ReceiptTailCutoffAdvanced,
		ReceiptOmissionInterval,
	} {
		if !hasTestReceiptKind(coldReceipts, want) {
			t.Fatalf("cold receipts missing %s: %+v", want, coldReceipts)
		}
	}

	// AnchorsRebuilt on a warm ledger emits state_rebuilt.
	rebuilt := cold.Clone()
	rebuilt.AnchorsRebuilt = true
	if f, rs := rebuilt.Transition(cold, true); f.Change != HistoryCutChangeRebuilt || !hasTestReceiptKind(rs, ReceiptStateRebuilt) {
		t.Fatalf("AnchorsRebuilt = %+v, %+v", f, rs)
	}

	// Notice disappearance + bodies regression + cut moving back (rows reappearing).
	back := HistoryCutState{
		Present:         true,
		Key:             baseKey,
		Authority:       "recall=false",
		RetainedDigests: map[int64][sha256.Size]byte{1: digestForTest("r1"), 2: digestForTest("r2"), 3: digestForTest("intent-3"), 7: digestForTest("row-7"), 8: digestForTest("row-8")},
		LastRetainedOrd: 8,
		MaxCanonicalOrd: 8,
	}
	fBack, rBack := back.Transition(cold, true)
	if fBack.Change != HistoryCutChangeRebuilt || !hasTestReceiptKind(rBack, ReceiptStateRebuilt) || !hasTestReceiptKind(rBack, ReceiptToolBodyProjected) || !hasTestReceiptKind(rBack, ReceiptOmissionInterval) {
		t.Fatalf("cut regression = %+v, %+v", fBack, rBack)
	}
}

func TestHistoryCutStateGenerationInvalidationAndConfigTransitions(t *testing.T) {
	baseKey := HistoryCutKey{Generation: 0, Provider: "anthropic", Model: "claude-sonnet", Window: 131072, Hard: 118000, Target: 90000}

	// Generation 0 -> 1 with summary A, then 1 -> 2 replacing summary A with B.
	gen1 := HistoryCutState{
		Present:           true,
		Key:               HistoryCutKey{Generation: 1, Provider: "anthropic", Model: "claude-sonnet", Window: 131072, Hard: 118000, Target: 90000},
		Authority:         "recall=false",
		CoveredThroughOrd: 4,
		CoveredThroughID:  "m4",
		Summaries:         []HistorySummaryState{{SourceID: "history:summary:s1", Digest: digestForTest("s1")}},
		RetainedDigests:   map[int64][sha256.Size]byte{5: digestForTest("r5"), 6: digestForTest("r6")},
		LastRetainedOrd:   6,
		MaxCanonicalOrd:   6,
	}
	gen2 := HistoryCutState{
		Present:           true,
		Key:               HistoryCutKey{Generation: 2, Provider: "anthropic", Model: "claude-sonnet", Window: 131072, Hard: 118000, Target: 90000},
		Authority:         "recall=false",
		CoveredThroughOrd: 6,
		CoveredThroughID:  "m6",
		Summaries:         []HistorySummaryState{{SourceID: "history:summary:s2", Digest: digestForTest("s2")}},
		RetainedDigests:   map[int64][sha256.Size]byte{7: digestForTest("r7")},
		LastRetainedOrd:   7,
		MaxCanonicalOrd:   7,
	}
	f12, r12 := gen2.Transition(gen1, true)
	if f12.Change != HistoryCutChangeViewChanged {
		t.Fatalf("gen1->gen2 change = %q, want %q", f12.Change, HistoryCutChangeViewChanged)
	}
	sawS1, sawS2 := false, false
	for _, r := range r12 {
		if r.Kind == ReceiptSummaryPublished && r.SourceID == "history:summary:s1" {
			sawS1 = true
		}
		if r.Kind == ReceiptSummaryPublished && r.SourceID == "history:summary:s2" {
			sawS2 = true
		}
	}
	if !sawS1 || !sawS2 {
		t.Fatalf("gen1->gen2 missing summary receipts: %+v", r12)
	}

	// View invalidation gen 2 -> gen 0: emits lineage_changed + summary removal + reappeared covered rows.
	gen0Invalid := HistoryCutState{
		Present:         true,
		Key:             baseKey,
		Authority:       "recall=false",
		RetainedDigests: map[int64][sha256.Size]byte{1: digestForTest("r1"), 2: digestForTest("r2"), 7: digestForTest("r7")},
		LastRetainedOrd: 7,
		MaxCanonicalOrd: 7,
	}
	fInv, rInv := gen0Invalid.Transition(gen2, true)
	if fInv.Change != HistoryCutChangeLineageChanged || !hasTestReceiptKind(rInv, ReceiptLineageChanged) || !hasTestReceiptKind(rInv, ReceiptStateRebuilt) {
		t.Fatalf("invalidation = %+v, %+v", fInv, rInv)
	}

	// Covered watermark change with same generation.
	wmChanged := gen1.Clone()
	wmChanged.CoveredThroughID = "m4-alt"
	if f, rs := wmChanged.Transition(gen1, true); f.Change != HistoryCutChangeLineageChanged || !hasTestReceiptKind(rs, ReceiptLineageChanged) {
		t.Fatalf("watermark change = %+v, %+v", f, rs)
	}

	// Config change (window doubled).
	cfgChanged := gen1.Clone()
	cfgChanged.Key.Window *= 2
	if f, rs := cfgChanged.Transition(gen1, true); f.Change != HistoryCutChangeConfigChanged || !hasTestReceiptKind(rs, ReceiptConfigChanged) {
		t.Fatalf("config change = %+v, %+v", f, rs)
	}

	// Rendering authority flip.
	authChanged := gen1.Clone()
	authChanged.Authority = "recall=true"
	if rs := authChanged.TransitionReceipts(gen1, true); !hasTestReceiptKind(rs, ReceiptRecoveryChanged) {
		t.Fatalf("authority change missing ReceiptRecoveryChanged: %+v", rs)
	}

	// Retained suffix mutation (edited ord 5 + unexplained deletion of ord 6).
	mut := gen1.Clone()
	mut.RetainedDigests = map[int64][sha256.Size]byte{5: digestForTest("r5-edited")}
	mut.LastRetainedOrd = 5
	mut.MaxCanonicalOrd = 5
	if f, rs := mut.Transition(gen1, true); f.Change != HistoryCutChangeLineageChanged || !hasTestReceiptKind(rs, ReceiptLineageChanged) {
		t.Fatalf("retained mutation = %+v, %+v", f, rs)
	}

	// Previously preserved row (ord <= CoveredThroughOrd) folding back under the
	// existing summary without a generation change emits ReceiptSummaryPublished.
	preservedIntent := gen1.Clone()
	preservedIntent.RetainedDigests[3] = digestForTest("intent-3")
	if f, rs := gen1.Transition(preservedIntent, true); f.Change != HistoryCutChangeViewChanged || !hasTestReceiptKind(rs, ReceiptSummaryPublished) {
		t.Fatalf("folded intent = %+v, %+v", f, rs)
	}

	// MergeOmissionIntervals merges overlapping/adjacent and drops invalid ranges.
	merged := MergeOmissionIntervals([]HistoryOmissionInterval{
		{From: 5, Through: 7},
		{From: 0, Through: 2},
		{From: 2, Through: 4},
		{From: 10, Through: 12},
		{From: 11, Through: 15},
	})
	if len(merged) != 2 || merged[0] != (HistoryOmissionInterval{From: 2, Through: 7}) || merged[1] != (HistoryOmissionInterval{From: 10, Through: 15}) {
		t.Fatalf("MergeOmissionIntervals = %+v", merged)
	}
}

func TestHistoryCutStateShortenedOrdsScopedReceipts(t *testing.T) {
	key := HistoryCutKey{Generation: 1, Provider: "anthropic", Model: "claude", Window: 131072}
	prev := HistoryCutState{
		Present:       true,
		Key:           key,
		WorkingSetOrd: 4,
		ShortenedOrds: []int64{7},
		RetainedDigests: map[int64][sha256.Size]byte{
			4: {4}, 5: {5}, 6: {6}, 7: {7}, 8: {8}, 9: {9},
		},
		LastRetainedOrd: 9,
		MaxCanonicalOrd: 9,
	}
	cur := HistoryCutState{
		Present:                     true,
		Key:                         key,
		WorkingSetOrd:               9,
		WorkingSetLimitingDimension: "rows",
		ShortenedOrds:               []int64{5, 7},
		RetainedDigests: map[int64][sha256.Size]byte{
			// 4 dropped; 5 newly shortened; 6 unshortened retained; 7 already shortened; 8 dropped.
			5: {5}, 6: {6}, 7: {7}, 9: {9},
		},
		LastRetainedOrd: 9,
		MaxCanonicalOrd: 9,
	}
	cloned := cur.Clone()
	cloned.ShortenedOrds[0] = 99
	if cur.ShortenedOrds[0] != 5 {
		t.Fatalf("Clone aliased ShortenedOrds: %+v", cur.ShortenedOrds)
	}

	facts, receipts := cur.Transition(prev, true)
	if facts.Change != HistoryCutChangeWorkAdvanced {
		t.Fatalf("change = %q, want %q", facts.Change, HistoryCutChangeWorkAdvanced)
	}
	covers := func(ord int64) bool {
		for _, r := range receipts {
			if r.Kind == ReceiptWorkingSetAdvanced && r.OrdFrom <= ord && ord <= r.OrdThrough {
				return true
			}
		}
		return false
	}
	for _, wantCovered := range []int64{4, 5, 8} {
		if !covers(wantCovered) {
			t.Fatalf("expected ReceiptWorkingSetAdvanced to cover ord %d; receipts=%+v", wantCovered, receipts)
		}
	}
	for _, wantExcluded := range []int64{6, 7} {
		if covers(wantExcluded) {
			t.Fatalf("ReceiptWorkingSetAdvanced must exclude ord %d; receipts=%+v", wantExcluded, receipts)
		}
	}
}
