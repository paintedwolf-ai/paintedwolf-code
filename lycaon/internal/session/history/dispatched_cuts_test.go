package history

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/messageview"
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

// TestPropertyReplacedSummariesNamedAcrossProjectionPreviewAndSendOrders holds
// the invariant: for any order of projections, previews, view publications, and
// sends (including projections interleaved mid-send), every summary replaced or
// removed between two sent requests is explicitly named in the second request's
// receipt record.
func TestPropertyReplacedSummariesNamedAcrossProjectionPreviewAndSendOrders(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{
		Tokens:         131072,
		TriggerPct:     80,
		HardCeilingPct: 90,
		TargetPct:      70,
	})

	for seed := int64(1); seed <= 12; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			svc, st := newCompactionManager(t, cfg)
			disableBackgroundCompaction(svc, cfg)

			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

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

			// Seed initial history so views can advance across multiple generations.
			var canonical []api.Message
			for range 4 {
				canonical = appendTurn()
			}
			nextGen := 1
			publishNextView := func() {
				if len(canonical) < 4 {
					return
				}
				coverIdx := min(len(canonical)-2, nextGen*2)
				if coverIdx < 1 {
					coverIdx = 1
				}
				sumID := fmt.Sprintf("sum-s%d-g%d", seed, nextGen)
				view := store.CompactionView{
					Generation:        nextGen,
					CoveredThroughOrd: canonical[coverIdx].Ord,
					CoveredThroughID:  canonical[coverIdx].ID,
					SourceSeq:         canonical[len(canonical)-1].Seq,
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

			var sent []modelcall.CompletionRequest
			var dispatchSeq uint64

			doSend := func(interleave bool) {
				hist, err := svc.Load(ctx, sess)
				testutil.FailErr(t, "load before send", err)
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
				sent = append(sent, fitted)
			}

			// Start with an initial view and send.
			publishNextView()
			doSend(false)

			// Execute 30 random operations mixing projections, previews, view
			// publications, appends, and normal/interleaved sends.
			for range 30 {
				switch rng.Intn(7) {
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
					_, err := svc.Load(ctx, sess)
					testutil.FailErr(t, "load", err)
				case 5:
					doSend(false)
				case 6:
					doSend(true)
				}
			}
			// Always finish with one final send so any pending view transition is observed.
			canonical = appendTurn()
			doSend(false)

			for i := 1; i < len(sent); i++ {
				prevSums := extractSummaryDigests(sent[i-1].Messages)
				curSums := extractSummaryDigests(sent[i].Messages)
				receipts := sent[i].Provenance.Receipts

				anyChanged := false
				for sid, prevDig := range prevSums {
					if curDig, still := curSums[sid]; !still || curDig != prevDig {
						anyChanged = true
						if !hasSummaryReceiptFor(receipts, sid) {
							t.Fatalf("send %d replaced/removed %s without naming it in receipts (gen %d -> %d, change=%q, receipts=%+v)",
								i, sid, sent[i-1].Debug.HistoryCut.Generation, sent[i].Debug.HistoryCut.Generation,
								sent[i].Debug.HistoryCut.Change, receipts)
						}
					}
				}
				for sid, curDig := range curSums {
					if prevDig, existed := prevSums[sid]; !existed || prevDig != curDig {
						anyChanged = true
						if !hasSummaryReceiptFor(receipts, sid) {
							t.Fatalf("send %d introduced/changed %s without naming it in receipts (gen %d -> %d, change=%q, receipts=%+v)",
								i, sid, sent[i-1].Debug.HistoryCut.Generation, sent[i].Debug.HistoryCut.Generation,
								sent[i].Debug.HistoryCut.Change, receipts)
						}
					}
				}
				if !anyChanged && sent[i].Debug.HistoryCut.Generation == sent[i-1].Debug.HistoryCut.Generation {
					for _, r := range receipts {
						if r.Kind == modelcall.ReceiptSummaryPublished && r.SourceID != "" {
							t.Fatalf("send %d emitted unexpected summary receipt %+v when summaries were unchanged", i, r)
						}
					}
				}
			}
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
	if req2.Debug.HistoryCut.Generation != 0 || req2.Debug.HistoryCut.Change != cutoffLineageChanged {
		t.Fatalf("req2 gen=%d change=%q, want 0 and %q", req2.Debug.HistoryCut.Generation, req2.Debug.HistoryCut.Change, cutoffLineageChanged)
	}
	if !hasSummaryReceiptFor(req2.Provenance.Receipts, "history:summary:sum-inv") {
		t.Fatalf("req2 missing summary removal receipt for history:summary:sum-inv: %+v", req2.Provenance.Receipts)
	}

	// 2. Rendering authority change (recall flipped via offered tools) emits ReceiptRecoveryChanged.
	req3, err := svc.FitRequest(ctx, sess, hist2, modelcall.CompletionRequest{
		Model:      sess.Model,
		Messages:   hist2,
		Tools:      []tools.ToolMeta{{Name: "recall"}},
		Provenance: &modelcall.PromptProvenance{AgentID: "coordinator"},
	}, &dispatchedHookBudgets{window: 131072}, nil)
	testutil.FailErr(t, "fit 3", err)
	sawRecovery := false
	for _, r := range req3.Provenance.Receipts {
		if r.Kind == modelcall.ReceiptRecoveryChanged && r.Reason == "rendering_authority_changed" {
			sawRecovery = true
		}
	}
	if !sawRecovery {
		t.Fatalf("req3 missing ReceiptRecoveryChanged on authority flip: %+v", req3.Provenance.Receipts)
	}

	// 3. Direct unit check of covered watermark change and middle-row insertion/deletion.
	var tracker cutoffTracker
	key := cutoffKey{generation: 1, provider: "mock", model: "mock", window: 131072}
	r3 := api.Message{ID: "m3", Ord: 3, Role: api.MessageRoleUser, Content: "u2"}
	r4 := api.Message{ID: "m4", Ord: 4, Role: api.MessageRoleAssistant, Content: "a2"}
	r5 := api.Message{ID: "m5", Ord: 5, Role: api.MessageRoleUser, Content: "u3"}
	_, _ = tracker.recordDispatched("s", requestBuild{
		key:             key,
		view:            &store.CompactionView{Generation: 1, CoveredThroughOrd: 2, CoveredThroughID: "m2"},
		canonicalSource: []api.Message{r3, r5},
	}, []api.Message{r3, r5}, []api.Message{r3, r5})
	// Watermark changed with same generation + inserted row r4 in the middle + deleted r5.
	facts, receipts := tracker.recordDispatched("s", requestBuild{
		key:             key,
		view:            &store.CompactionView{Generation: 1, CoveredThroughOrd: 2, CoveredThroughID: "m2-other"},
		canonicalSource: []api.Message{r3, r4},
	}, []api.Message{r3, r4}, []api.Message{r3, r4})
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

	// 4. Older generation update must not regress newer generation anchors, and
	// clearAnchors must clear sessions while preserving dispatched history.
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
	if _, ok := tracker.dispatched.Load("s"); !ok {
		t.Fatal("clearAnchors should preserve dispatched cut state")
	}
}
