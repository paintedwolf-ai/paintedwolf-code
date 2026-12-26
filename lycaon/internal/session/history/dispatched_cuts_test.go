package history

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand"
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
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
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
	ctx := t.Context()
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
			rng := rand.New(rand.NewSource(seed))
			svc, st := newCompactionManager(t, cfg)
			disableBackgroundCompaction(svc, cfg)

			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			scope := observability.PromptCacheScope{
				SessionID:  sess.ID,
				AgentID:    "coordinator",
				ProviderID: "anthropic",
				Model:      "claude-sonnet",
			}
			ledger := providerwire.NewPromptCacheLedger()
			now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)

			nextTurn := 1
			appendTurn := func() []api.Message {
				msgs := []api.Message{
					{
						ID:        fmt.Sprintf("u-%d", nextTurn),
						Role:      api.MessageRoleUser,
						Origin:    api.MessageOriginUser,
						Authority: api.ContentAuthorityUser,
						Content:   fmt.Sprintf("User turn %d", nextTurn),
						ContentParts: []api.MessageContentPart{{
							Content:   fmt.Sprintf("User turn %d", nextTurn),
							Origin:    api.MessageOriginUser,
							Authority: api.ContentAuthorityUser,
						}},
					},
					{
						ID:      fmt.Sprintf("a-%d", nextTurn),
						Role:    api.MessageRoleAssistant,
						Content: fmt.Sprintf("Assistant turn %d", nextTurn),
					},
				}
				nextTurn++
				return appendAndReload(t, st, sess.ID, msgs...)
			}

			var canonical []api.Message
			for range 4 {
				canonical = appendTurn()
			}
			nextGen := 1
			publishNextView := func() {
				var gerr error
				canonical, gerr = st.Transcript.GetMessages(ctx, sess.ID)
				testutil.FailErr(t, "reload canonical before publish", gerr)
				if len(canonical) < 4 {
					return
				}
				coverIdx := min(len(canonical)-2, nextGen*2)
				if coverIdx < 1 {
					coverIdx = 1
				}
				var maxSeq int64
				for _, m := range canonical {
					if m.Seq > maxSeq {
						maxSeq = m.Seq
					}
				}
				sumID := fmt.Sprintf("sum-s%d-g%d", seed, nextGen)
				view := store.CompactionView{
					Generation:        nextGen,
					CoveredThroughOrd: canonical[coverIdx].Ord,
					CoveredThroughID:  canonical[coverIdx].ID,
					SourceSeq:         maxSeq,
					Messages:          []api.Message{makeCompactionSummaryMsg(sumID, fmt.Sprintf("Summary seed %d gen %d", seed, nextGen))},
				}
				testutil.FailErr(t, "publish view", st.Compaction.PutCompactionView(ctx, sess.ID, view))
				nextGen++
			}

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
						AttemptID:   fmt.Sprintf("att-%d-%d", seed, seq),
					},
				}
			}

			var dispatchSeq uint64
			var succeeded []modelcall.CompletionRequest

			fitOne := func(interleave bool) modelcall.CompletionRequest {
				hist, err := svc.Load(ctx, sess)
				testutil.FailErr(t, "load before fit", err)
				dispatchSeq++
				req := buildReq(hist, dispatchSeq)
				budgets := &dispatchedHookBudgets{window: 131072}
				if interleave {
					budgets.onCall = func() {
						publishNextView()
						sessCopy := *sess
						_, projErr := svc.Project(ctx, &sessCopy)
						testutil.FailErr(t, "interleaved project", projErr)
					}
				}
				fitted, err := svc.FitRequest(ctx, sess, hist, req, budgets, nil)
				testutil.FailErr(t, "fit request", err)
				return fitted
			}

			observe := func(req modelcall.CompletionRequest, failed bool, stepLabel string) {
				now = now.Add(5 * time.Second)
				// Assign a monotonic dispatch sequence for foreground delivery order.
				req = req
				if req.Provenance != nil {
					req.Provenance = req.Provenance.Clone()
					dispatchSeq++
					req.Provenance.DispatchSeq = dispatchSeq
					req.Provenance.AttemptID = fmt.Sprintf("obs-%d-%d", seed, dispatchSeq)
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
				obs := ledger.Observe(scope, req, policy, usage, now, now.Add(time.Second), failed)
				if failed {
					return
				}
				if obs.UnattributedEdits != 0 {
					t.Fatalf("%s: break ledger reported %d unattributed edits: changes=%+v",
						stepLabel, obs.UnattributedEdits, obs.SemanticChanges)
				}
				testutil.FailErr(t, stepLabel+" ValidateBreakLedger", providerwire.ValidateBreakLedger(obs))
				if len(succeeded) > 0 {
					prevReq := succeeded[len(succeeded)-1]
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
				succeeded = append(succeeded, req)
			}

			// Initial view and cold baseline send.
			publishNextView()
			observe(fitOne(false), false, "initial")

			// Execute 32 random operations including failed sends, concurrent fitted
			// requests sent in either order, and anchor clears / cut regressions.
			for step := range 32 {
				label := fmt.Sprintf("seed-%d-step-%d", seed, step)
				switch rng.Intn(10) {
				case 0:
					canonical = appendTurn()
				case 1:
					publishNextView()
				case 2:
					sessCopy := *sess
					_, err := svc.Project(ctx, &sessCopy)
					testutil.FailErr(t, "project", err)
				case 3:
					hist, err := svc.Load(ctx, sess)
					testutil.FailErr(t, "load for preview", err)
					err = svc.PreviewFitRequest(ctx, sess, hist, buildReq(hist, 0), &dispatchedHookBudgets{window: 131072})
					testutil.FailErr(t, "preview fit", err)
				case 4:
					// Failed/stopped send: fitted with a fresh view/state, then fails
					// before committing to the ledger baseline.
					req := fitOne(rng.Intn(2) == 0)
					observe(req, true, label+"-failed")
				case 5:
					observe(fitOne(false), false, label+"-send")
				case 6:
					observe(fitOne(true), false, label+"-interleaved-send")
				case 7:
					// Two requests fitted concurrently (reqA under older state, reqB
					// after view/append), then delivered in EITHER order (A->B or B->A).
					reqA := fitOne(false)
					canonical = appendTurn()
					if rng.Intn(2) == 0 {
						publishNextView()
					}
					reqB := fitOne(false)
					if rng.Intn(2) == 0 {
						observe(reqA, false, label+"-concurrent-A-first")
						observe(reqB, false, label+"-concurrent-B-second")
					} else {
						observe(reqB, false, label+"-concurrent-B-first")
						observe(reqA, false, label+"-concurrent-A-second")
					}
				case 8:
					// Simulate held-anchor reset (restart / LRU eviction) so cuts can move back.
					svc.ForgetSessionState(sess.ID)
				case 9:
					// Invalidate covered row so view drops back to gen 0 and covered rows reappear.
					if len(canonical) > 0 {
						ed := canonical[0]
						ed.Content = fmt.Sprintf("edited-%d-%d", seed, step)
						_, err := st.Transcript.UpdateMessage(ctx, sess.ID, ed.ID, ed)
						testutil.FailErr(t, "edit covered row", err)
						canonical, err = st.Transcript.GetMessages(ctx, sess.ID)
						testutil.FailErr(t, "reload canonical", err)
					}
				}
			}

			// Final successful send observes any pending state transition.
			canonical = appendTurn()
			observe(fitOne(false), false, "final")
		})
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
	_, err = st.Transcript.UpdateMessage(ctx, sess.ID, edited.ID, edited)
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

	// 2. Rendering authority change (recall flipped via offered tools) emits ReceiptRecoveryChanged.
	req3, err := svc.FitRequest(ctx, sess, hist2, modelcall.CompletionRequest{
		Model:      sess.Model,
		Messages:   hist2,
		Tools:      []tools.ToolMeta{{Name: "recall"}},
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

	// 3. Direct unit check of covered watermark change, middle-row insertion/deletion,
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
	body := "working-set pressure payload " + strings.Repeat("0123456789abcdef ", 40)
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
