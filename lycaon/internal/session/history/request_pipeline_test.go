package history

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// wireRequest takes one request through loading, assembly, fitting, and the real
// provider serialization, as a prompt turn does after each tool batch.
type wireRequest struct {
	svc      *Service
	sess     *api.Session
	provider *openaicompat.Provider
	frame    string
	budgets  fixedBudgets
}

func (w wireRequest) render(t *testing.T) ([]api.Message, []string) {
	t.Helper()
	ctx := t.Context()
	loaded, err := w.svc.Load(ctx, w.sess)
	testutil.FailErr(t, "load", err)
	assembled, _, err := w.svc.Assemble(ctx, w.sess, loaded, "")
	testutil.FailErr(t, "assemble", err)
	req := requestFor(w.sess, w.frame, transcript.Project(api.FilterPromptHistory(assembled)))
	if w.svc != nil && w.svc.recordsReadable != nil && w.svc.recordsReadable(ctx, w.sess) {
		ctx = recordsReachCtx(t)
		req = requestForWithRecords(t, w.sess, w.frame, transcript.Project(api.FilterPromptHistory(assembled)))
	}
	req.Model = "fixture-model"
	fitted, err := w.svc.FitRequest(ctx, w.sess, assembled, req, w.budgets, nil)
	testutil.FailErr(t, "fit", err)
	body, err := w.provider.RenderRequest(ctx, fitted)
	testutil.FailErr(t, "render", err)
	var wire struct {
		Messages []json.RawMessage `json:"messages"`
	}
	testutil.FailErr(t, "decode", json.Unmarshal(body, &wire))
	rows := make([]string, len(wire.Messages))
	for i, raw := range wire.Messages {
		rows[i] = string(raw)
	}
	return fitted.Messages, rows
}

func commonPrefix(a, b []string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// A turn longer than the row bound, with bodies of very different sizes, under a
// published view. One replayed request must stay within budget, keep its exchanges
// whole, and extend the previous request's wire messages between explained cuts.
func TestLongTurnThroughLoadPublishFitAndWire_AC_KV_06_AC_KV_07_AC_KV_09(t *testing.T) {
	t.Parallel()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 196608, TriggerPct: 31, HardCeilingPct: 31, TargetPct: 15})
	svc, sqlStore, sess := stableTurnSession(t, cfg)
	svc.SetCompactor(compaction.NewSimpleCompactor(cfg, &scriptedProvider{script: []func() (string, error){answerShort}}))
	// Recall lets a fit project oversized bodies, the path this request must hold across.
	svc.recordsReadable = func(context.Context, *api.Session) bool { return true }
	canonical := seedTurn(t, sqlStore, sess.ID, 40, strings.Repeat("early observation ", 30))
	publishCoverage(t, svc, sqlStore, sess, canonical, canonical[30].Ord, 1)

	request := wireRequest{svc: svc, sess: sess, frame: strings.Repeat("Standing instructions. ", 400), budgets: fixedBudgets{window: cfg.ModelContextWindow},
		provider: openaicompat.New("fixture", "http://127.0.0.1:1", "fixture", []modelinfo.Entry{{ID: "fixture-model"}}).WithProfile(providerprofile.Fireworks())}
	sizes := []int{40, 900, 120, 6000, 300, 2600, 80, 12000, 500, 1500, 60, 3500}
	var previous []string
	held, moved, longest := 0, 0, 0
	const appends = 480
	for step := range appends {
		body := strings.Repeat("observation ", sizes[step%len(sizes)]/12+1)
		testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, turnExchange(5000+step, fmt.Sprintf("%d %s", step, body))...))
		rows, wire := request.render(t)
		if input := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(rows)); input > cfg.HardCeilingTokens {
			t.Fatalf("step %d: %d tokens over the %d ceiling", step, input, cfg.HardCeilingTokens)
		}
		if got := countID(rows, "opener"); got != 1 {
			t.Fatalf("step %d: opener appears %d times", step, got)
		}
		assertPairedExchanges(t, rows)
		if len(wire) != len(rows) {
			t.Fatalf("step %d: adapter dropped rows, %d of %d reached the wire", step, len(wire), len(rows))
		}
		longest = max(longest, len(rows))
		if previous != nil {
			// The final row of the previous request is the row before this append.
			if commonPrefix(previous, wire) == len(previous) {
				held++
			} else {
				moved++
			}
		}
		previous = wire
	}
	t.Logf("held %d, moved %d, longest %d rows", held, moved, longest)
	if moved == 0 {
		t.Fatalf("the fixture never reached its ceiling, longest %d rows", longest)
	}
	if moved*8 > held+moved {
		t.Fatalf("prefix moved on %d of %d requests", moved, held+moved)
	}
}

// The same turn at the row bound of the live budget, with small bodies: nothing but
// the row count can move the start of history, and it must not move per request.
func TestRowBoundHoldsAcrossALongActiveTurn_AC_KV_03(t *testing.T) {
	t.Parallel()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 196608})
	normalized, err := compaction.NormalizeConfig(cfg)
	testutil.FailErr(t, "normalize", err)
	svc, sqlStore, sess := stableTurnSession(t, normalized)
	seedTurn(t, sqlStore, sess.ID, 200, "small")
	maxRows := canonicalTailBounds(normalized).maxRows
	if maxRows >= 600 {
		t.Fatalf("row bound %d is out of the fixture's reach", maxRows)
	}
	starts := map[int64]bool{}
	var firstStart, prevStart int64
	for step := range 200 {
		exchangeID := 5000 + step
		body := fmt.Sprintf("small-%d", step)
		testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, turnExchange(exchangeID, body)...))
		loaded, err := svc.Load(t.Context(), sess)
		testutil.FailErr(t, "load", err)
		assertPairedExchanges(t, loaded)
		if countID(loaded, "opener") != 1 {
			t.Fatalf("step %d: opener count = %d, want 1", step, countID(loaded, "opener"))
		}
		// Retained canonical rows must stay within the row bound (plus opener/notice overhead).
		canonicalCount := 0
		for _, r := range loaded {
			if r.Ord > 0 {
				canonicalCount++
			}
		}
		if canonicalCount > maxRows+1 {
			t.Fatalf("step %d: retained canonical rows = %d, exceeds row bound %d (+opener)", step, canonicalCount, maxRows)
		}
		// The newest complete exchange must always be present at the tail.
		wantAssistant := fmt.Sprintf("assistant-%d", exchangeID)
		wantResult := fmt.Sprintf("result-%d", exchangeID)
		if len(loaded) < 2 || loaded[len(loaded)-2].ID != wantAssistant || loaded[len(loaded)-1].ID != wantResult {
			t.Fatalf("step %d: newest exchange (%s, %s) missing at tail", step, wantAssistant, wantResult)
		}
		start := firstRetainedOrd(loaded)
		if firstStart == 0 {
			firstStart = start
		}
		if start < prevStart {
			t.Fatalf("step %d: retained start regressed from %d to %d", step, prevStart, start)
		}
		prevStart = start
		starts[start] = true
	}
	if len(starts) < 2 || prevStart <= firstStart {
		t.Fatalf("row bound never advanced history start: starts=%d first=%d last=%d", len(starts), firstStart, prevStart)
	}
	// One move per 32-row cycle over 400 rows.
	if len(starts) > 400/PrefixGridRowStep+1 {
		t.Fatalf("history start moved to %d positions over 400 rows", len(starts))
	}
}

// With an oversized body on record, a fit sizes body projection and the retained
// tail itself. They must leave the reserve too, or every append moves the cut.
func TestFitHoldsItsCutWhenBodiesBoundIt_AC_KV_04(t *testing.T) {
	t.Parallel()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 196608, TriggerPct: 31, HardCeilingPct: 31, TargetPct: 15})
	svc, sqlStore, sess := stableTurnSession(t, cfg)
	svc.recordsReadable = func(context.Context, *api.Session) bool { return true }
	body := strings.Repeat("observation ", 125)
	seedTurn(t, sqlStore, sess.ID, 200, body)
	testutil.FailErr(t, "append oversized body", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, turnExchange(4999, strings.Repeat("large observation ", 400))...))
	request := wireRequest{svc: svc, sess: sess, frame: strings.Repeat("Standing instructions. ", 400), budgets: fixedBudgets{window: cfg.ModelContextWindow},
		provider: openaicompat.New("fixture", "http://127.0.0.1:1", "fixture", []modelinfo.Entry{{ID: "fixture-model"}}).WithProfile(providerprofile.Fireworks())}
	var previous []string
	moved := 0
	const appends = 128
	for step := range appends {
		exchangeID := 5000 + step
		marker := fmt.Sprintf("step-%d-body ", step)
		testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID, turnExchange(exchangeID, marker+body)...))
		rows, wire := request.render(t)
		if input := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(rows)); input > cfg.HardCeilingTokens {
			t.Fatalf("step %d: %d tokens over the %d ceiling", step, input, cfg.HardCeilingTokens)
		}
		assertPairedExchanges(t, rows)
		if len(wire) != len(rows) {
			t.Fatalf("step %d: wire length %d != fitted length %d", step, len(wire), len(rows))
		}
		wantCall := fmt.Sprintf("call-%d", exchangeID)
		wantAssistant := fmt.Sprintf("assistant-%d", exchangeID)
		wantResult := fmt.Sprintf("result-%d", exchangeID)
		if len(rows) < 2 || rows[len(rows)-2].ID != wantAssistant || rows[len(rows)-1].ID != wantResult {
			t.Fatalf("step %d: newest exchange (%s, %s) missing at tail of fitted rows", step, wantAssistant, wantResult)
		}
		tailWire := wire[len(wire)-2] + wire[len(wire)-1]
		if !strings.Contains(tailWire, wantCall) || !strings.Contains(tailWire, marker) {
			t.Fatalf("step %d: newest paired exchange (%s, %q) missing from wire tail", step, wantCall, marker)
		}
		if previous != nil && commonPrefix(previous, wire) != len(previous) {
			moved++
		}
		previous = wire
	}
	t.Logf("moved %d of %d", moved, appends-1)
	if moved == 0 {
		t.Fatal("body-bounded fit never triggered a cut transition")
	}
	if moved*4 > appends {
		t.Fatalf("cut moved on %d of %d appends", moved, appends-1)
	}
}
