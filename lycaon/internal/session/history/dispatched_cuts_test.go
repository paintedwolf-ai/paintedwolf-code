package history

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

type dispatchedHookBudgets struct {
	window int
	onCall func()
	called bool
}

func (b *dispatchedHookBudgets) RequestBudget(_ context.Context, _ string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	if !b.called && b.onCall != nil {
		b.called = true
		b.onCall()
	}
	return modelcall.RequestBudget{
		Window:   b.window,
		Input:    modelcall.EstimateRequestInput(req),
		Output:   4096,
		Headroom: 1024,
	}
}

func makeCompactionSummaryMsg(id, text string) api.Message {
	return api.Message{
		ID:      id,
		Role:    api.MessageRoleAssistant,
		Content: text,
		ContentParts: []api.MessageContentPart{{
			Source:  api.ContentSourceCompactionSummary,
			Content: text,
		}},
	}
}

func extractSummaryDigests(msgs []api.Message) map[string][sha256.Size]byte {
	out := make(map[string][sha256.Size]byte)
	for _, m := range msgs {
		if !messageview.IsCompactionSummary(m.ContentParts) || m.ID == "" {
			continue
		}
		dig, _ := fittedMessageDigest(m)
		out["history:summary:"+m.ID] = dig
	}
	return out
}

func hasSummaryReceiptFor(receipts []modelcall.PromptChangeReceipt, sourceID string) bool {
	for _, r := range receipts {
		if r.Kind == modelcall.ReceiptSummaryPublished && r.Tier == modelcall.PromptSourceTierHistory && r.SourceID == sourceID {
			return true
		}
	}
	return false
}

// TestPropertyBreakLedgerAttributesAllHistoryTransitionsAcrossOrders holds the
// end-to-end break-ledger invariant: across any order of projections, previews,
// view publications, failed/canceled sends, concurrent fitted requests sent in
// either order, and cut regressions (anchors cleared / older generation sent
// later), between any two successful calls in providerwire.PromptCacheLedger
// nothing is Unattributed and every replaced summary is explicitly named.
func TestPropertyBreakLedgerAttributesAllHistoryTransitionsAcrossOrders(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{
		Tokens:         131072,
		TriggerPct:     80,
		HardCeilingPct: 90,
		TargetPct:      70,
	})
	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}

	for seed := int64(1); seed <= 12; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			runBreakLedgerPropertySeed(t, cfg, policy, seed)
		})
	}
}

type breakLedgerPropHarness struct {
	t           *testing.T
	svc         *Service
	st          *store.Repositories
	sess        *api.Session
	scope       observability.PromptCacheScope
	policy      providerprofile.PromptCachePolicy
	ledger      *providerwire.PromptCacheLedger
	now         time.Time
	seed        int64
	nextTurn    int
	nextGen     int
	dispatchSeq uint64
	canonical   []api.Message
	succeeded   []modelcall.CompletionRequest
}

func (h *breakLedgerPropHarness) appendTurn() {
	msgs := []api.Message{
		{
			ID:        fmt.Sprintf("u-%d", h.nextTurn),
			Role:      api.MessageRoleUser,
			Origin:    api.MessageOriginUser,
			Authority: api.ContentAuthorityUser,
			Content:   fmt.Sprintf("User turn %d", h.nextTurn),
			ContentParts: []api.MessageContentPart{{
				Content:   fmt.Sprintf("User turn %d", h.nextTurn),
				Origin:    api.MessageOriginUser,
				Authority: api.ContentAuthorityUser,
			}},
		},
		{
			ID:      fmt.Sprintf("a-%d", h.nextTurn),
			Role:    api.MessageRoleAssistant,
			Content: fmt.Sprintf("Assistant turn %d", h.nextTurn),
		},
	}
	h.nextTurn++
	h.canonical = appendAndReload(h.t, h.st, h.sess.ID, msgs...)
}

func (h *breakLedgerPropHarness) publishNextView() {
	ctx := h.t.Context()
	var err error
	h.canonical, err = h.st.Transcript.GetMessages(ctx, h.sess.ID)
	testutil.FailErr(h.t, "reload canonical before publish", err)
	if len(h.canonical) < 4 {
		return
	}
	coverIdx := max(1, min(len(h.canonical)-2, h.nextGen*2))
	var maxSeq int64
	for _, m := range h.canonical {
		if m.Seq > maxSeq {
			maxSeq = m.Seq
		}
	}
	sumID := fmt.Sprintf("sum-s%d-g%d", h.seed, h.nextGen)
	view := store.CompactionView{
		Generation:        h.nextGen,
		CoveredThroughOrd: h.canonical[coverIdx].Ord,
		CoveredThroughID:  h.canonical[coverIdx].ID,
		SourceSeq:         maxSeq,
		Messages:          []api.Message{makeCompactionSummaryMsg(sumID, fmt.Sprintf("Summary seed %d gen %d", h.seed, h.nextGen))},
	}
	testutil.FailErr(h.t, "publish view", h.st.Compaction.PutCompactionView(ctx, h.sess.ID, view))
	h.nextGen++
}

func (h *breakLedgerPropHarness) buildReq(hist []api.Message, seq uint64) modelcall.CompletionRequest {
	standing := api.Message{
		ID:                    "standing",
		Role:                  api.MessageRoleSystem,
		Content:               "Standing prompt.",
		ContextPinned:         true,
		PromptCacheBreakpoint: api.PromptCacheTierStanding,
	}
	msgs := make([]api.Message, 0, len(hist)+1)
	msgs = append(msgs, standing)
	for i, m := range hist {
		if i == len(hist)-1 {
			m.PromptCacheBreakpoint = api.PromptCacheTierHistory
		}
		msgs = append(msgs, m)
	}
	return modelcall.CompletionRequest{
		Model:    h.sess.Model,
		Messages: msgs,
		Provenance: &modelcall.PromptProvenance{
			AgentID:     "coordinator",
			DispatchSeq: seq,
			AttemptID:   fmt.Sprintf("att-%d-%d", h.seed, seq),
		},
	}
}

func (h *breakLedgerPropHarness) fitOne(interleave bool) modelcall.CompletionRequest {
	ctx := h.t.Context()
	hist, err := h.svc.Load(ctx, h.sess)
	testutil.FailErr(h.t, "load before fit", err)
	h.dispatchSeq++
	req := h.buildReq(hist, h.dispatchSeq)
	budgets := &dispatchedHookBudgets{window: 131072}
	if interleave {
		budgets.onCall = func() {
			h.publishNextView()
			sessCopy := *h.sess
			_, projErr := h.svc.Project(ctx, &sessCopy)
			testutil.FailErr(h.t, "interleaved project", projErr)
		}
	}
	fitted, err := h.svc.FitRequest(ctx, h.sess, hist, req, budgets, nil)
	testutil.FailErr(h.t, "fit request", err)
	return fitted
}

func (h *breakLedgerPropHarness) observe(req modelcall.CompletionRequest, failed bool, stepLabel string) {
	h.now = h.now.Add(5 * time.Second)
	if req.Provenance != nil {
		req.Provenance = req.Provenance.Clone()
		h.dispatchSeq++
		req.Provenance.DispatchSeq = h.dispatchSeq
		req.Provenance.AttemptID = fmt.Sprintf("obs-%d-%d", h.seed, h.dispatchSeq)
	}
	usage := modelcall.TokenUsage{
		Present:                  true,
		PromptTokens:             600,
		CacheReadInputTokens:     200,
		CacheCreationInputTokens: 400,
	}
	if failed {
		usage = modelcall.TokenUsage{}
	}
	obs := h.ledger.Observe(h.scope, req, h.policy, usage, h.now, h.now.Add(time.Second), failed)
	if failed {
		return
	}
	if obs.UnattributedEdits != 0 {
		h.t.Fatalf("%s: break ledger reported %d unattributed edits: changes=%+v",
			stepLabel, obs.UnattributedEdits, obs.SemanticChanges)
	}
	testutil.FailErr(h.t, stepLabel+" ValidateBreakLedger", providerwire.ValidateBreakLedger(obs))
	if len(h.succeeded) > 0 {
		assertSummaryReceiptsBetween(h.t, stepLabel, h.succeeded[len(h.succeeded)-1], req)
	}
	h.succeeded = append(h.succeeded, req)
}

func runBreakLedgerPropertySeed(t *testing.T, cfg compaction.CompactionConfig, policy providerprofile.PromptCachePolicy, seed int64) {
	t.Helper()
	ctx := t.Context()
	rng := rand.New(rand.NewSource(seed))
	svc, st := newCompactionManager(t, cfg)
	disableBackgroundCompaction(svc, cfg)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	h := &breakLedgerPropHarness{
		t:        t,
		svc:      svc,
		st:       st,
		sess:     sess,
		scope:    observability.PromptCacheScope{SessionID: sess.ID, AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"},
		policy:   policy,
		ledger:   providerwire.NewPromptCacheLedger(),
		now:      time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC),
		seed:     seed,
		nextTurn: 1,
		nextGen:  1,
	}
	for range 4 {
		h.appendTurn()
	}
	h.publishNextView()
	h.observe(h.fitOne(false), false, "initial")

	for step := range 32 {
		label := fmt.Sprintf("seed-%d-step-%d", seed, step)
		switch rng.Intn(10) {
		case 0:
			h.appendTurn()
		case 1:
			h.publishNextView()
		case 2:
			sessCopy := *sess
			_, err := svc.Project(ctx, &sessCopy)
			testutil.FailErr(t, "project", err)
		case 3:
			hist, err := svc.Load(ctx, sess)
			testutil.FailErr(t, "load for preview", err)
			err = svc.PreviewFitRequest(ctx, sess, hist, h.buildReq(hist, 0), &dispatchedHookBudgets{window: 131072})
			testutil.FailErr(t, "preview fit", err)
		case 4:
			h.observe(h.fitOne(rng.Intn(2) == 0), true, label+"-failed")
		case 5:
			h.observe(h.fitOne(false), false, label+"-send")
		case 6:
			h.observe(h.fitOne(true), false, label+"-interleaved-send")
		case 7:
			reqA := h.fitOne(false)
			h.appendTurn()
			if rng.Intn(2) == 0 {
				h.publishNextView()
			}
			reqB := h.fitOne(false)
			if rng.Intn(2) == 0 {
				h.observe(reqA, false, label+"-concurrent-A-first")
				h.observe(reqB, false, label+"-concurrent-B-second")
			} else {
				h.observe(reqB, false, label+"-concurrent-B-first")
				h.observe(reqA, false, label+"-concurrent-A-second")
			}
		case 8:
			svc.ForgetSessionState(sess.ID)
		case 9:
			if len(h.canonical) > 0 {
				ed := h.canonical[0]
				ed.Content = fmt.Sprintf("edited-%d-%d", seed, step)
				_, err := storetest.ReplaceMessage(ctx, st.Transcript, sess.ID, ed.ID, ed)
				testutil.FailErr(t, "edit covered row", err)
				h.canonical, err = st.Transcript.GetMessages(ctx, sess.ID)
				testutil.FailErr(t, "reload canonical", err)
			}
		}
	}

	h.appendTurn()
	h.observe(h.fitOne(false), false, "final")
}

func assertSummaryReceiptsBetween(t *testing.T, stepLabel string, prevReq, req modelcall.CompletionRequest) {
	t.Helper()
	prevSums := extractSummaryDigests(prevReq.Messages)
	curSums := extractSummaryDigests(req.Messages)
	_, receipts := req.Provenance.History.Transition(prevReq.Provenance.History, prevReq.Provenance.History.Present)
	anyChanged := false
	for sid, prevDig := range prevSums {
		if curDig, still := curSums[sid]; !still || curDig != prevDig {
			anyChanged = true
			if !hasSummaryReceiptFor(receipts, sid) {
				t.Fatalf("%s: replaced/removed %s without naming it in receipts (gen %d -> %d, receipts=%+v)",
					stepLabel, sid, prevReq.Debug.HistoryCut.Generation, req.Debug.HistoryCut.Generation, receipts)
			}
		}
	}
	for sid, curDig := range curSums {
		if prevDig, existed := prevSums[sid]; !existed || prevDig != curDig {
			anyChanged = true
			if !hasSummaryReceiptFor(receipts, sid) {
				t.Fatalf("%s: introduced/changed %s without naming it in receipts (gen %d -> %d, receipts=%+v)",
					stepLabel, sid, prevReq.Debug.HistoryCut.Generation, req.Debug.HistoryCut.Generation, receipts)
			}
		}
	}
	if !anyChanged && req.Debug.HistoryCut.Generation == prevReq.Debug.HistoryCut.Generation {
		for _, r := range receipts {
			if r.Kind == modelcall.ReceiptSummaryPublished && r.SourceID != "" {
				t.Fatalf("%s: emitted unexpected summary receipt %+v when summaries were unchanged", stepLabel, r)
			}
		}
	}
}

func TestDispatchedCutsDetectsInvalidationWatermarkAuthorityAndRetainedMutations(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{
		Tokens:         131072,
		TriggerPct:     80,
		HardCeilingPct: 90,
		TargetPct:      70,
	})
	svc, st := newCompactionManager(t, cfg)
	disableBackgroundCompaction(svc, cfg)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	canonical := appendAndReload(t, st, sess.ID,
		api.Message{ID: "m1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "u1"},
		api.Message{ID: "m2", Role: api.MessageRoleAssistant, Content: "a1"},
		api.Message{ID: "m3", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "u2"},
		api.Message{ID: "m4", Role: api.MessageRoleAssistant, Content: "a2"},
	)

	// 1. View invalidation: gen 1 -> gen 0 (covered row edited) emits lineage_changed + summary removal receipt.
	view1 := store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: canonical[1].Ord,
		CoveredThroughID:  canonical[1].ID,
		SourceSeq:         canonical[len(canonical)-1].Seq,
		Messages:          []api.Message{makeCompactionSummaryMsg("sum-inv", "Summary 1..2")},
	}
	testutil.FailErr(t, "put view 1", st.Compaction.PutCompactionView(ctx, sess.ID, view1))
	hist1, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "load 1", err)
	req1, err := svc.FitRequest(ctx, sess, hist1, modelcall.CompletionRequest{
		Model:      sess.Model,
		Messages:   hist1,
		Provenance: &modelcall.PromptProvenance{AgentID: "coordinator"},
	}, &dispatchedHookBudgets{window: 131072}, nil)
	testutil.FailErr(t, "fit 1", err)
	if req1.Debug.HistoryCut.Generation != 1 {
		t.Fatalf("req1 generation = %d, want 1", req1.Debug.HistoryCut.Generation)
	}

	// Edit covered row m2 -> view becomes non-current -> req2 drops back to gen 0.
	edited := canonical[1]
	edited.Content = "a1 edited"
	_, err = storetest.ReplaceMessage(ctx, st.Transcript, sess.ID, edited.ID, edited)
	testutil.FailErr(t, "edit covered row", err)
	hist2, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "load 2", err)
	req2, err := svc.FitRequest(ctx, sess, hist2, modelcall.CompletionRequest{
		Model:      sess.Model,
		Messages:   hist2,
		Provenance: &modelcall.PromptProvenance{AgentID: "coordinator"},
	}, &dispatchedHookBudgets{window: 131072}, nil)
	testutil.FailErr(t, "fit 2", err)
	facts2, receipts2 := req2.Provenance.History.Transition(req1.Provenance.History, req1.Provenance.History.Present)
	if facts2.Generation != 0 || facts2.Change != cutoffLineageChanged {
		t.Fatalf("req2 gen=%d change=%q, want 0 and %q", facts2.Generation, facts2.Change, cutoffLineageChanged)
	}
	if !hasSummaryReceiptFor(receipts2, "history:summary:sum-inv") {
		t.Fatalf("req2 missing summary removal receipt for history:summary:sum-inv: %+v", receipts2)
	}

	// 2. Rendering authority change (recordsReadable flipped) emits ReceiptRecoveryChanged.
	svc.recordsReadable = func(context.Context, *api.Session) bool { return true }
	req3, err := svc.FitRequest(ctx, sess, hist2, modelcall.CompletionRequest{
		Model:      sess.Model,
		Messages:   hist2,
		Provenance: &modelcall.PromptProvenance{AgentID: "coordinator"},
	}, &dispatchedHookBudgets{window: 131072}, nil)
	testutil.FailErr(t, "fit 3", err)
	_, receipts3 := req3.Provenance.History.Transition(req2.Provenance.History, req2.Provenance.History.Present)
	sawRecovery := false
	for _, r := range receipts3 {
		if r.Kind == modelcall.ReceiptRecoveryChanged && r.Reason == "rendering_authority_changed" {
			sawRecovery = true
		}
	}
	if !sawRecovery {
		t.Fatalf("req3 missing ReceiptRecoveryChanged on authority flip: %+v", receipts3)
	}
}

func TestDispatchedCutsDetectsWatermarkRegressionAndConcurrentFitCut(t *testing.T) {
	// 1. Direct unit check of covered watermark change, middle-row insertion/deletion,
	// and reappearing rows when a cut moves back.
	key := cutoffKey{generation: 1, provider: "mock", model: "mock", window: 131072}
	r1 := api.Message{ID: "m1", Ord: 1, Role: api.MessageRoleUser, Content: "u1"}
	r2 := api.Message{ID: "m2", Ord: 2, Role: api.MessageRoleTool, Content: "tool-projected"}
	r3 := api.Message{ID: "m3", Ord: 3, Role: api.MessageRoleUser, Content: "u2"}
	r4 := api.Message{ID: "m4", Ord: 4, Role: api.MessageRoleAssistant, Content: "a2"}
	r5 := api.Message{ID: "m5", Ord: 5, Role: api.MessageRoleUser, Content: "u3"}
	prevState := buildHistoryCutState(requestBuild{
		key:             key,
		view:            &store.CompactionView{Generation: 1, CoveredThroughOrd: 2, CoveredThroughID: "m2"},
		canonicalSource: []api.Message{r3, r5},
	}, []api.Message{r3, r5}, []api.Message{r3, r5}, false)
	curState := buildHistoryCutState(requestBuild{
		key:             key,
		view:            &store.CompactionView{Generation: 1, CoveredThroughOrd: 2, CoveredThroughID: "m2-other"},
		canonicalSource: []api.Message{r3, r4},
	}, []api.Message{r3, r4}, []api.Message{r3, r4}, false)
	facts, receipts := curState.Transition(prevState, true)
	if facts.Change != cutoffLineageChanged {
		t.Fatalf("watermark change = %q, want %q", facts.Change, cutoffLineageChanged)
	}
	sawWatermark, sawRetained := false, false
	for _, r := range receipts {
		if r.Kind == modelcall.ReceiptLineageChanged && r.Reason == "covered_watermark_changed" {
			sawWatermark = true
		}
		if r.Kind == modelcall.ReceiptLineageChanged && r.Reason == "retained_suffix_mutated" {
			sawRetained = true
		}
	}
	if !sawWatermark || !sawRetained {
		t.Fatalf("expected watermark and retained receipts, got %+v", receipts)
	}

	// Cut moving back (fit + bodies regressed) emits ReceiptStateRebuilt for
	// reappearing rows and ReceiptToolBodyProjected for restored tool bodies.
	tightPrev := buildHistoryCutState(requestBuild{
		key:             cutoffKey{provider: "mock", model: "mock", window: 131072},
		fit:             markRow(r3),
		bodies:          2,
		canonicalSource: []api.Message{r3, r4, r5},
	}, []api.Message{r1, r2, r3, r4, r5}, []api.Message{r3, r4, r5}, false)
	widerCur := buildHistoryCutState(requestBuild{
		key:             cutoffKey{provider: "mock", model: "mock", window: 131072},
		canonicalSource: []api.Message{r1, r2, r3, r4, r5},
	}, []api.Message{r1, r2, r3, r4, r5}, []api.Message{r1, r2, r3, r4, r5}, false)
	backFacts, backReceipts := widerCur.Transition(tightPrev, true)
	if backFacts.Change != cutoffRebuilt {
		t.Fatalf("cut regression change = %q, want %q", backFacts.Change, cutoffRebuilt)
	}
	sawReappeared, sawBodyRestored := false, false
	for _, r := range backReceipts {
		if r.Kind == modelcall.ReceiptStateRebuilt && r.OrdFrom == 1 && r.OrdThrough == 2 {
			sawReappeared = true
		}
		if r.Kind == modelcall.ReceiptToolBodyProjected && r.OrdFrom == 1 && r.OrdThrough == 2 {
			sawBodyRestored = true
		}
	}
	if !sawReappeared || !sawBodyRestored {
		t.Fatalf("cut regression missing reappeared/body receipts: %+v", backReceipts)
	}

	// 4. noteFitMark must return THIS request's own cut, not a higher cut held
	// by another concurrent request of the same generation.
	var tracker cutoffTracker
	rows := []api.Message{r1, r2, r3, r4, r5}
	// Request B cuts further (keeps only r5) and projects tool body r2.
	fitB, bodiesB := tracker.noteFitMark(key, "s", rows, []api.Message{r5})
	if fitB.ord != 5 || bodiesB != 0 {
		t.Fatalf("req B cut = (%d, %d), want (5, 0)", fitB.ord, bodiesB)
	}
	// Request A only cut through r1 (keeps r2..r5); must report ord 2, NOT 5,
	// while tracker retains monotonic max 5.
	fitA, bodiesA := tracker.noteFitMark(key, "s", rows, []api.Message{r2, r3, r4, r5})
	if fitA.ord != 2 || bodiesA != 0 {
		t.Fatalf("req A cut = (%d, %d), want (2, 0) (must not inherit req B's cut)", fitA.ord, bodiesA)
	}
	if held, _ := tracker.peekHeldFitMark(key, "s", rows); held.ord != 5 {
		t.Fatalf("tracker held fit = %d, want monotonic max 5", held.ord)
	}

	// 5. Older generation update must not regress newer generation anchors, and
	// clearAnchors must clear sessions.
	gen2 := cutoffKey{generation: 2, provider: "mock", model: "mock", window: 131072}
	tracker.update("s", gen2, []api.Message{r3, r4}, func(st *cutoffState) {
		st.tail = markRow(r4)
		st.work = markRow(r4)
	})
	gen1 := cutoffKey{generation: 1, provider: "mock", model: "mock", window: 131072}
	var staleLocalOrd int64
	tracker.update("s", gen1, []api.Message{r3, r4}, func(st *cutoffState) {
		st.tail = markRow(r3)
		staleLocalOrd = st.tail.ord
	})
	if staleLocalOrd != 3 {
		t.Fatalf("older update should still compute local state, got tail ord %d", staleLocalOrd)
	}
	if heldTail, _ := tracker.peekTailMark(gen2, "s", []api.Message{r3, r4}); heldTail.ord != 4 {
		t.Fatalf("older generation update regressed gen2 tail anchor: got %d, want 4", heldTail.ord)
	}
	tracker.clearAnchors("s")
	if tracker.hasSession("s") {
		t.Fatal("clearAnchors did not remove held anchors")
	}

	// 6. consumeRebuilt returns false when no anchor entry exists (so a session
	// with Generation > 0 and no anchor entry never emits repeated state_rebuilt
	// waivers), and returns true once after an actual anchor rebuild.
	if tracker.consumeRebuilt("no-anchor-sess") {
		t.Fatal("consumeRebuilt returned true when no anchor entry existed")
	}
	noAnchorView := &store.CompactionView{Generation: 1, CoveredThroughOrd: 2, CoveredThroughID: "m2"}
	s1 := buildHistoryCutState(requestBuild{key: key, view: noAnchorView, canonicalSource: []api.Message{r3, r4}}, []api.Message{r3, r4}, []api.Message{r3, r4}, tracker.consumeRebuilt("no-anchor-sess"))
	s2 := buildHistoryCutState(requestBuild{key: key, view: noAnchorView, canonicalSource: []api.Message{r3, r4, r5}}, []api.Message{r3, r4, r5}, []api.Message{r3, r4, r5}, tracker.consumeRebuilt("no-anchor-sess"))
	if f, rs := s2.Transition(s1, true); f.Change != "" || len(rs) != 0 {
		t.Fatalf("consecutive sends with no anchor entry must not emit state_rebuilt: change=%q receipts=%+v", f.Change, rs)
	}
	// After an actual anchor rebuild (update on empty tracker), consumeRebuilt fires once.
	tracker.update("rebuilt-sess", key, []api.Message{r3, r4}, func(st *cutoffState) { st.tail = markRow(r3) })
	if !tracker.consumeRebuilt("rebuilt-sess") {
		t.Fatal("expected consumeRebuilt=true once after anchor rebuild")
	}
	if tracker.consumeRebuilt("rebuilt-sess") {
		t.Fatal("expected consumeRebuilt=false on subsequent call after consumption")
	}
}

// TestSummaryPublishedAndWorkingSetAdvancedBetweenSameTwoSends verifies the
// combined transition (no restart) where a new compaction summary is published
// AND the active turn's working set advances between the same two sends,
// asserting zero unattributed edits in providerwire.PromptCacheLedger and
// explicit summary receipts for both replaced and new summaries.
func TestSummaryPublishedAndWorkingSetAdvancedBetweenSameTwoSends(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{
		Tokens:         32768,
		TriggerPct:     80,
		HardCeilingPct: 90,
		TargetPct:      70,
	})
	svc, st := newCompactionManager(t, cfg)
	disableBackgroundCompaction(svc, cfg)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Seed an initial earlier turn + active turn opener + tool exchanges.
	seed := []api.Message{
		{ID: "u-old", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Earlier task.", ContentParts: []api.MessageContentPart{{Content: "Earlier task.", Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser}}},
		{ID: "a-old", Role: api.MessageRoleAssistant, Content: "Earlier done."},
		{ID: "u-cur", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Long implementation turn.", ContentParts: []api.MessageContentPart{{Content: "Long implementation turn.", Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser}}},
	}
	appendAndReload(t, st, sess.ID, seed...)
	body := "working-set pressure payload " + strings.Repeat("0123456789abcdef ", 200)
	for i := 1; i <= 4; i++ {
		appendAndReload(t, st, sess.ID, turnExchange(i, body)...)
	}
	canonical, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read canonical 1", err)

	// Publish generation 1 covering through ord 2.
	testutil.FailErr(t, "put view 1", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: canonical[1].Ord,
		CoveredThroughID:  canonical[1].ID,
		SourceSeq:         canonical[len(canonical)-1].Seq,
		Messages:          []api.Message{makeCompactionSummaryMsg("sum-ws-1", "Summary generation 1.")},
	}))

	standing := api.Message{
		ID:                    "standing",
		Role:                  api.MessageRoleSystem,
		Content:               "Standing prompt.",
		ContextPinned:         true,
		PromptCacheBreakpoint: api.PromptCacheTierStanding,
	}
	buildReq := func(hist []api.Message, seq uint64) modelcall.CompletionRequest {
		msgs := make([]api.Message, 0, len(hist)+1)
		msgs = append(msgs, standing)
		for i, m := range hist {
			if i == len(hist)-1 {
				m.PromptCacheBreakpoint = api.PromptCacheTierHistory
			}
			msgs = append(msgs, m)
		}
		return modelcall.CompletionRequest{
			Model:    sess.Model,
			Messages: msgs,
			Provenance: &modelcall.PromptProvenance{
				AgentID:     "coordinator",
				DispatchSeq: seq,
				AttemptID:   fmt.Sprintf("ws-att-%d", seq),
			},
		}
	}

	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	scope := observability.PromptCacheScope{SessionID: sess.ID, AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}
	ledger := providerwire.NewPromptCacheLedger()
	t0 := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)

	// Send 1 under generation 1.
	hist1, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "load 1", err)
	req1, err := svc.FitRequest(ctx, sess, hist1, buildReq(hist1, 1), &dispatchedHookBudgets{window: 32768}, nil)
	testutil.FailErr(t, "fit 1", err)
	obs1 := ledger.Observe(scope, req1, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1000, CacheCreationInputTokens: 1000}, t0, t0.Add(time.Second), false)
	testutil.FailErr(t, "validate send 1", providerwire.ValidateBreakLedger(obs1))

	// Between send 1 and send 2: append enough active-turn exchanges to force a
	// working-set advance AND publish generation 2 replacing sum-ws-1 with sum-ws-2.
	for i := 5; i <= 40; i++ {
		appendAndReload(t, st, sess.ID, turnExchange(i, body)...)
	}
	canonical, err = st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read canonical 2", err)
	var maxSeq int64
	for _, m := range canonical {
		if m.Seq > maxSeq {
			maxSeq = m.Seq
		}
	}
	testutil.FailErr(t, "put view 2", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        2,
		CoveredThroughOrd: canonical[5].Ord,
		CoveredThroughID:  canonical[5].ID,
		SourceSeq:         maxSeq,
		Messages:          []api.Message{makeCompactionSummaryMsg("sum-ws-2", "Summary generation 2.")},
	}))

	// Send 2: both summary replacement and working-set advance occur together.
	hist2, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "load 2", err)
	req2, err := svc.FitRequest(ctx, sess, hist2, buildReq(hist2, 2), &dispatchedHookBudgets{window: 32768}, nil)
	testutil.FailErr(t, "fit 2", err)
	if req2.Provenance.History.WorkingSetOrd <= req1.Provenance.History.WorkingSetOrd {
		t.Fatalf("expected working set to advance between send 1 (%d) and send 2 (%d)",
			req1.Provenance.History.WorkingSetOrd, req2.Provenance.History.WorkingSetOrd)
	}
	obs2 := ledger.Observe(scope, req2, policy, modelcall.TokenUsage{Present: true, PromptTokens: 1200, CacheReadInputTokens: 200, CacheCreationInputTokens: 1000}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
	if obs2.UnattributedEdits != 0 {
		t.Fatalf("send 2 reported %d unattributed edits: %+v", obs2.UnattributedEdits, obs2.SemanticChanges)
	}
	testutil.FailErr(t, "validate send 2", providerwire.ValidateBreakLedger(obs2))

	_, receipts2 := req2.Provenance.History.Transition(req1.Provenance.History, true)
	if !hasSummaryReceiptFor(receipts2, "history:summary:sum-ws-1") || !hasSummaryReceiptFor(receipts2, "history:summary:sum-ws-2") {
		t.Fatalf("send 2 missing summary receipts for sum-ws-1 and sum-ws-2: %+v", receipts2)
	}
	sawWorkAdv := false
	for _, r := range receipts2 {
		if r.Kind == modelcall.ReceiptWorkingSetAdvanced {
			sawWorkAdv = true
		}
	}
	if !sawWorkAdv {
		t.Fatalf("send 2 missing ReceiptWorkingSetAdvanced: %+v", receipts2)
	}
}

// TestShortenedRowReceiptsTable verifies in one table that:
//  1. A row newly shortened by spliceView when working_set_advanced moves past
//     it receives a scoped receipt (0 unattributed edits).
//  2. An edited retained row in the same range that was not shortened receives
//     no receipt and is flagged as unattributed by PromptCacheLedger.
//  3. A row both newly shortened and canonically edited in the same step
//     records the canonical lineage mutation, and a later unauthorized edit to
//     an already-shortened row is flagged as unattributed.
func TestShortenedRowReceiptsTable(t *testing.T) {
	ctx := t.Context()
	key := cutoffKey{generation: 1, provider: "anthropic", model: "claude-sonnet", window: 131072}
	policy := providerprofile.PromptCachePolicy{
		Mode:      providerprofile.PromptCacheExplicitBreakpoints,
		ColdAfter: providerprofile.CacheDuration(5 * time.Minute),
	}
	t0 := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC)

	makeRow := func(id string, ord int64, role api.MessageRole, content string) api.Message {
		msg := api.Message{ID: id, Ord: ord, Seq: ord, Role: role, Content: content}
		if role == api.MessageRoleUser {
			msg.Origin = api.MessageOriginUser
			msg.Authority = api.ContentAuthorityUser
			msg.ContentParts = []api.MessageContentPart{{Content: content, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser}}
		}
		return msg
	}
	reqFor := func(seq uint64, rows []api.Message, state modelcall.HistoryCutState) modelcall.CompletionRequest {
		msgs := make([]api.Message, 0, len(rows)+1)
		msgs = append(msgs, api.Message{
			ID: "standing", Role: api.MessageRoleSystem, Content: "Standing prompt.",
			ContextPinned: true, PromptCacheBreakpoint: api.PromptCacheTierStanding,
		})
		for i, r := range rows {
			if i == len(rows)-1 {
				r.PromptCacheBreakpoint = api.PromptCacheTierHistory
			}
			msgs = append(msgs, r)
		}
		req := modelcall.CompletionRequest{
			Model: "claude-sonnet", Messages: msgs,
			Provenance: &modelcall.PromptProvenance{
				AgentID: "coordinator", DispatchSeq: seq, AttemptID: fmt.Sprintf("tbl-%d", seq),
			},
		}
		facts := state.Facts()
		req.Debug.HistoryCut = facts
		attachFittedProvenance(&req, "shortened-tbl", nil, facts, state, nil)
		return req
	}

	cases := []struct {
		name               string
		mutateUnshortened  bool
		mutateCanonicalToo bool
		wantUnattributed   bool
		wantLineageReceipt bool
	}{
		{name: "row_shortened_by_cut"},
		{name: "edited_unshortened_row_in_same_range", mutateUnshortened: true, wantUnattributed: true},
		{name: "row_shortened_and_canonically_edited_same_step", mutateCanonicalToo: true, wantLineageReceipt: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			canonical1 := []api.Message{
				makeRow("u1", 1, api.MessageRoleUser, "Task opener."),
				makeRow("a2", 2, api.MessageRoleAssistant, "Full tool call output that will be shortened."),
				makeRow("a3", 3, api.MessageRoleAssistant, "Retained unshortened row in same cut range."),
				makeRow("a4", 4, api.MessageRoleAssistant, "Recent working set row."),
			}
			shortenedA2 := canonical1[1]
			shortenedA2.Content = "[shortened chunk]"
			shortenedA2.ContentParts = []api.MessageContentPart{{Content: "[shortened chunk]", Source: api.ContentSourceCompactedChunk}}
			shortenedA2.CompactedChunk = &api.CompactedChunkMeta{OriginalTokens: 500, CompactedTokens: 20, Strategy: "truncate"}

			// View covers through ord 3; ord 2 is shortened, ord 3 is copied verbatim.
			view := &store.CompactionView{
				Generation: 1, CoveredThroughOrd: 3, CoveredThroughID: "a3",
				Messages: []api.Message{
					makeCompactionSummaryMsg("sum-tbl", "Earlier summary."),
					shortenedA2,
					canonical1[2],
				},
			}

			// Send 1: working set starts at ord 2 (replacedThrough = 1), so ord 2 and 3
			// are rendered from canonical1; simulate ord 2 not yet shortened by using a
			// view without shortenedA2 on send 1 (or working set advancing onto ord 2..3).
			viewSend1 := &store.CompactionView{
				Generation: 1, CoveredThroughOrd: 1, CoveredThroughID: "u1",
				Messages: []api.Message{makeCompactionSummaryMsg("sum-tbl", "Earlier summary.")},
			}
			out1, short1, err := spliceView(ctx, canonical1, viewSend1, "", 2)
			testutil.FailErr(t, "splice send 1", err)
			state1 := buildHistoryCutState(requestBuild{
				view: view, key: key, work: markRow(canonical1[1]), workDim: cutoffLimitRows,
				shortenedOrds: short1, canonicalSource: canonical1,
			}, canonical1, out1, false)

			// Send 2: working set advances to ord 4 (replacedThrough = 3).
			canonical2 := append([]api.Message(nil), canonical1...)
			if tc.mutateCanonicalToo {
				canonical2[1].Content = "Canonical content mutated in same step."
				canonical2[1].Seq = 99
			}
			out2, short2, err := spliceView(ctx, canonical2, view, "", 4)
			testutil.FailErr(t, "splice send 2", err)
			if tc.mutateUnshortened {
				for i := range out2 {
					if out2[i].ID == "a3" {
						out2[i].Content = "UNAUTHORIZED EDIT ON UNSHORTENED ROW"
					}
				}
			}
			state2 := buildHistoryCutState(requestBuild{
				view: view, key: key, work: markRow(canonical2[3]), workDim: cutoffLimitRows,
				shortenedOrds: short2, canonicalSource: canonical2,
			}, canonical2, out2, false)

			scope := observability.PromptCacheScope{SessionID: "shortened-tbl-" + tc.name, AgentID: "coordinator", ProviderID: "anthropic", Model: "claude-sonnet"}
			ledger := providerwire.NewPromptCacheLedger()
			obs1 := ledger.Observe(scope, reqFor(1, out1, state1), policy, modelcall.TokenUsage{Present: true, PromptTokens: 400, CacheCreationInputTokens: 400}, t0, t0.Add(time.Second), false)
			testutil.FailErr(t, "validate send 1", providerwire.ValidateBreakLedger(obs1))

			obs2 := ledger.Observe(scope, reqFor(2, out2, state2), policy, modelcall.TokenUsage{Present: true, PromptTokens: 350, CacheReadInputTokens: 100, CacheCreationInputTokens: 250}, t0.Add(10*time.Second), t0.Add(11*time.Second), false)
			if tc.wantUnattributed {
				if obs2.UnattributedEdits == 0 {
					t.Fatalf("expected unattributed edit on unshortened row, got 0 (changes=%+v)", obs2.SemanticChanges)
				}
				if providerwire.ValidateBreakLedger(obs2) == nil {
					t.Fatalf("expected ValidateBreakLedger to fail for unshortened row edit")
				}
				return
			}
			if obs2.UnattributedEdits != 0 {
				t.Fatalf("expected 0 unattributed edits, got %d (changes=%+v)", obs2.UnattributedEdits, obs2.SemanticChanges)
			}
			testutil.FailErr(t, "validate send 2", providerwire.ValidateBreakLedger(obs2))
			if tc.wantLineageReceipt {
				_, rc2 := state2.Transition(state1, true)
				sawLineage := false
				for _, r := range rc2 {
					if r.Kind == modelcall.ReceiptLineageChanged && r.OrdFrom <= 2 && 2 <= r.OrdThrough {
						sawLineage = true
					}
				}
				if !sawLineage {
					t.Fatalf("expected ReceiptLineageChanged covering ord 2 on canonical mutation, got %+v", rc2)
				}
			}
		})
	}
}

// An answer settles after the feedback on its drafts, so its row joins behind
// rows with a higher ord. Nothing already sent changed, and nothing is recorded
// as changed; the same row in front of them is a change.
func TestAnswerSettledAfterItsFeedbackIsAnAppend(t *testing.T) {
	row := func(ord int64) api.Message {
		return api.Message{ID: fmt.Sprintf("row-%d", ord), Ord: ord, Role: api.MessageRoleAssistant, Content: "text"}
	}
	build := func(rows ...api.Message) modelcall.HistoryCutState {
		return buildHistoryCutState(requestBuild{key: cutoffKey{provider: "mock", model: "mock", window: 131072}, canonicalSource: rows}, rows, rows, false)
	}
	before := build(row(1), row(3), row(4))
	for name, tc := range map[string]struct {
		sent    []api.Message
		changed bool
	}{
		"behind them":      {sent: []api.Message{row(1), row(3), row(4), row(2), row(5)}},
		"in front of them": {sent: []api.Message{row(1), row(2), row(3), row(4), row(5)}, changed: true},
	} {
		_, receipts := build(tc.sent...).Transition(before, true)
		if got := slices.ContainsFunc(receipts, func(r modelcall.PromptChangeReceipt) bool { return r.Kind == modelcall.ReceiptLineageChanged }); got != tc.changed {
			t.Errorf("%s: recorded as changed = %v, want %v: %+v", name, got, tc.changed, receipts)
		}
	}
}

// A skill's text stands after the tool results that loaded it. When a cut takes
// those away it moves, and the record names the cut; without one it does not.
func TestSkillTextMovedByACutIsRecorded(t *testing.T) {
	skill := func(text string) api.Message {
		return api.Message{ID: "host-skill-procedure", Role: api.MessageRoleSystem, Content: text,
			RequestAssembly: requestframe.State{Role: requestframe.SkillProcedure}}
	}
	row := func(ord int64) api.Message {
		return api.Message{ID: fmt.Sprintf("row-%d", ord), Ord: ord, Role: api.MessageRoleAssistant, Content: "text"}
	}
	key := cutoffKey{provider: "mock", model: "mock", window: 131072}
	all := []api.Message{row(1), row(2), row(3), row(4)}
	before := buildHistoryCutState(requestBuild{key: key, canonicalSource: all},
		all, []api.Message{all[0], all[1], skill("steps"), all[2], all[3]}, false)
	for name, tc := range map[string]struct {
		work int64
		sent []api.Message
		want bool
	}{
		"cut away its results": {work: 2, sent: []api.Message{all[2], skill("steps"), all[3]}, want: true},
		"taken out by the cut": {work: 2, sent: []api.Message{all[2], all[3]}, want: true},
		"other text":           {work: 2, sent: []api.Message{all[2], skill("other steps"), all[3]}},
		"moved without a cut":  {sent: []api.Message{all[0], all[1], all[2], skill("steps"), all[3]}},
	} {
		after := buildHistoryCutState(requestBuild{key: key, work: cutoffMark{ord: tc.work}, canonicalSource: all}, all, tc.sent, false)
		entry := modelcall.PromptSourceEntry{SourceID: "history:host-skill-procedure", Tier: modelcall.PromptSourceTierHistory, RowKind: "system", Revision: "gen:0"}
		_, receipts := after.Transition(before, true)
		got := slices.ContainsFunc(receipts, func(r modelcall.PromptChangeReceipt) bool { return r.CoversReorder(entry) })
		if got != tc.want {
			t.Errorf("%s: recorded = %v, want %v: %+v", name, got, tc.want, receipts)
		}
	}
}
