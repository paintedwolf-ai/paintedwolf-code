package promptcache

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type hookBudgets struct {
	window int
	onCall func()
	called bool
}

func (b *hookBudgets) RequestBudget(_ context.Context, _ string, req modelcall.CompletionRequest) modelcall.RequestBudget {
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

func layoutFromFitted(callID string, req modelcall.CompletionRequest) sentLayout {
	layout := sentLayout{
		call:       callID,
		Generation: req.Debug.HistoryCut.Generation,
		Change:     req.Debug.HistoryCut.Change,
	}
	if prov := req.Provenance; prov != nil {
		layout.selection = prov.ToolSelection
		layout.standing = prov.Standing.Clone()
		layout.history = prov.History.Clone()
		layout.tools = modelcall.BuildPromptProvenance(nil, req.Tools, "", "", "").Sources
		for _, src := range prov.Sources {
			if src.Tier == modelcall.PromptSourceTierStanding {
				layout.standingEntries = append(layout.standingEntries, src)
			}
			layout.Sources = append(layout.Sources, sentLayoutSource{
				ID:      src.SourceID,
				Tier:    string(src.Tier),
				From:    src.OrdFrom,
				Through: src.OrdThrough,
				Digest:  hex.EncodeToString(src.ContentDigest[:]),
			})
		}
		for _, r := range prov.Receipts {
			layout.Receipts = append(layout.Receipts, sentLayoutReceipt{
				Kind:      string(r.Kind),
				Tier:      string(r.Tier),
				Source:    r.SourceID,
				Reason:    r.Reason,
				Revision:  r.Revision,
				RequestID: r.RequestID,
				From:      r.OrdFrom,
				Through:   r.OrdThrough,
			})
		}
	}
	return layout
}

func summaryMessage(id, text string) api.Message {
	return api.Message{
		ID:      id,
		Role:    api.MessageRoleAssistant,
		Content: text,
		ContentParts: []api.MessageContentPart{{
			Source:  "compaction_summary",
			Content: text,
		}},
	}
}

// TestInterleavedProjectionDoesNotStealSummaryCutRecord reproduces the exact
// interleaving where request 1 is built from generation 1 (summary A), a second
// projection takes over generation 2 (summary B) before request 1 finishes, and
// request 2 is then built from generation 2. Request 1 must report generation 1
// and request 2 must record the summary replacement so append-only validation
// succeeds.
func TestInterleavedProjectionDoesNotStealSummaryCutRecord(t *testing.T) {
	ctx := t.Context()
	data := storetest.New(t, testdbseed.DefaultProjectID)
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{
		Tokens:         131072,
		TriggerPct:     80,
		HardCeilingPct: 90,
		TargetPct:      70,
	})
	workspace := sessionscope.New(data.Sessions)
	svc := history.New(
		data.Sessions,
		data.Transcript,
		data.Compaction,
		lifecycle.New(data.Sessions),
		workspace,
		limits.New(settings.DefaultSessionLimits(), workspace),
		nil,
		func(context.Context, *api.Session) bool { return false },
	)
	svc.SetDataDir(t.TempDir())
	svc.SetCompactor(compaction.NewSimpleCompactor(cfg, nil))
	svc.Compactor = nil
	t.Cleanup(svc.Wait)

	sess, err := data.Sessions.Create(ctx, api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	var seed []api.Message
	for i := 1; i <= 6; i++ {
		seed = append(seed,
			api.Message{
				ID:        fmt.Sprintf("user-%d", i),
				Role:      api.MessageRoleUser,
				Origin:    api.MessageOriginUser,
				Authority: api.ContentAuthorityUser,
				Content:   fmt.Sprintf("User turn %d", i),
				ContentParts: []api.MessageContentPart{{
					Content:   fmt.Sprintf("User turn %d", i),
					Origin:    api.MessageOriginUser,
					Authority: api.ContentAuthorityUser,
				}},
			},
			api.Message{
				ID:      fmt.Sprintf("asst-%d", i),
				Role:    api.MessageRoleAssistant,
				Content: fmt.Sprintf("Assistant turn %d", i),
			},
		)
	}
	testutil.FailErr(t, "append seed transcript", data.Transcript.AppendMessages(ctx, sess.ID, seed...))
	canonical, err := data.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read canonical transcript", err)

	// Publish generation 1 covering through canonical[3] (ord 4).
	view1 := store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: canonical[3].Ord,
		CoveredThroughID:  canonical[3].ID,
		SourceSeq:         canonical[3].Seq,
		Messages:          []api.Message{summaryMessage("summary-gen-1", "Summary for generation 1.")},
	}
	testutil.FailErr(t, "publish view gen 1", data.Compaction.PutCompactionView(ctx, sess.ID, view1))

	// Load and prepare request 1 under generation 1.
	hist1, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "load history 1", err)
	standing := api.Message{
		ID:                    "standing-system",
		Role:                  api.MessageRoleSystem,
		Content:               "Standing system prompt.",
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
				AttemptID:   fmt.Sprintf("att-%d", seq),
			},
		}
	}
	req1 := buildReq(hist1, 1)

	// While request 1 is in flight (after applyView has spliced summary-gen-1,
	// before FitRequest finalizes facts/receipts), publish generation 2 and let
	// a second projection (Project) take over generation 2.
	interleave := &hookBudgets{
		window: 131072,
		onCall: func() {
			view2 := store.CompactionView{
				Generation:        2,
				CoveredThroughOrd: canonical[7].Ord,
				CoveredThroughID:  canonical[7].ID,
				SourceSeq:         canonical[7].Seq,
				Messages:          []api.Message{summaryMessage("summary-gen-2", "Summary for generation 2.")},
			}
			testutil.FailErr(t, "publish view gen 2", data.Compaction.PutCompactionView(ctx, sess.ID, view2))
			sessCopy := *sess
			_, projErr := svc.Project(ctx, &sessCopy)
			testutil.FailErr(t, "interleaved second projection", projErr)
		},
	}

	fitted1, err := svc.FitRequest(ctx, sess, hist1, req1, interleave, nil)
	testutil.FailErr(t, "fit request 1", err)
	layout1 := layoutFromFitted("call-1", fitted1)

	// Append a new user turn and send request 2 under generation 2.
	testutil.FailErr(t, "append turn 7", data.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID:        "user-7",
		Role:      api.MessageRoleUser,
		Origin:    api.MessageOriginUser,
		Authority: api.ContentAuthorityUser,
		Content:   "User turn 7",
		ContentParts: []api.MessageContentPart{{
			Content:   "User turn 7",
			Origin:    api.MessageOriginUser,
			Authority: api.ContentAuthorityUser,
		}},
	}))
	hist2, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "load history 2", err)
	req2 := buildReq(hist2, 2)
	fitted2, err := svc.FitRequest(ctx, sess, hist2, req2, fixedBudgets{window: 131072}, nil)
	testutil.FailErr(t, "fit request 2", err)
	layout2 := layoutFromFitted("call-2", fitted2)
	if layout2.history.Present {
		facts2, _ := layout2.history.Transition(layout1.history, layout1.history.Present)
		layout2.Change = facts2.Change
	}
	layout2.Receipts = append(layout2.Receipts, transitionReceipts(layout1, layout2)...)

	if err := validateAppendOnly(layout1, layout2); err != nil {
		t.Fatalf("send 2: %v (gen1=%d gen2=%d change=%q receipts=%s)",
			err, layout1.Generation, layout2.Generation, layout2.Change, receiptKinds(layout2.Receipts))
	}
	if layout1.Generation != 1 || layout2.Generation != 2 {
		t.Fatalf("expected request generations 1 -> 2, got %d -> %d", layout1.Generation, layout2.Generation)
	}
	sawOld, sawNew := false, false
	for _, r := range layout2.Receipts {
		if r.Kind == string(modelcall.ReceiptSummaryPublished) && r.Tier == string(modelcall.PromptSourceTierHistory) {
			if r.Source == "history:summary:summary-gen-1" {
				sawOld = true
			}
			if r.Source == "history:summary:summary-gen-2" {
				sawNew = true
			}
		}
	}
	if !sawOld || !sawNew {
		t.Fatalf("send 2 must name both replaced and new summaries in receipts (sawOld=%v sawNew=%v, receipts=%+v)",
			sawOld, sawNew, layout2.Receipts)
	}
}
